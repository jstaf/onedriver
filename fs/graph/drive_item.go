package graph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// DriveTypePersonal and friends represent the possible different values for a
// drive's type when fetched from the API.
const (
	DriveTypePersonal   = "personal"
	DriveTypeBusiness   = "business"
	DriveTypeSharepoint = "documentLibrary"
)

// DriveItemParent describes a DriveItem's parent in the Graph API
// https://docs.microsoft.com/en-us/onedrive/developer/rest-api/resources/itemreference
type DriveItemParent struct {
	//TODO Path is technically available, but we shouldn't use it
	Path      string `json:"path,omitempty"`
	ID        string `json:"id,omitempty"`
	DriveID   string `json:"driveId,omitempty"`
	DriveType string `json:"driveType,omitempty"` // personal | business | documentLibrary
}

// Folder is used for parsing only
// https://docs.microsoft.com/en-us/onedrive/developer/rest-api/resources/folder
type Folder struct {
	ChildCount uint32 `json:"childCount,omitempty"`
}

// Hashes are integrity hashes used to determine if file content has changed.
// https://docs.microsoft.com/en-us/onedrive/developer/rest-api/resources/hashes
type Hashes struct {
	SHA1Hash     string `json:"sha1Hash,omitempty"`
	QuickXorHash string `json:"quickXorHash,omitempty"`
}

// File is used for checking for changes in local files (relative to the server).
// https://docs.microsoft.com/en-us/onedrive/developer/rest-api/resources/file
type File struct {
	Hashes Hashes `json:"hashes,omitempty"`
}

// Deleted is used for detecting when items get deleted on the server
// https://docs.microsoft.com/en-us/onedrive/developer/rest-api/resources/deleted
type Deleted struct {
	State string `json:"state,omitempty"`
}

// RemoteItem describes an item that lives in a different drive than the one it
// is listed in, like a folder from another SharePoint site that was added as a
// shortcut to the user's OneDrive.
// https://learn.microsoft.com/en-us/onedrive/developer/rest-api/resources/remoteitem
type RemoteItem struct {
	ID     string           `json:"id,omitempty"`
	Name   string           `json:"name,omitempty"`
	Size   uint64           `json:"size,omitempty"`
	Parent *DriveItemParent `json:"parentReference,omitempty"`
	Folder *Folder          `json:"folder,omitempty"`
	File   *File            `json:"file,omitempty"`
}

// DriveItem contains the data fields from the Graph API
// https://docs.microsoft.com/en-us/onedrive/developer/rest-api/resources/driveitem
type DriveItem struct {
	ID               string           `json:"id,omitempty"`
	Name             string           `json:"name,omitempty"`
	Size             uint64           `json:"size,omitempty"`
	ModTime          *time.Time       `json:"lastModifiedDatetime,omitempty"`
	Parent           *DriveItemParent `json:"parentReference,omitempty"`
	Folder           *Folder          `json:"folder,omitempty"`
	File             *File            `json:"file,omitempty"`
	Deleted          *Deleted         `json:"deleted,omitempty"`
	RemoteItem       *RemoteItem      `json:"remoteItem,omitempty"`
	ConflictBehavior string           `json:"@microsoft.graph.conflictBehavior,omitempty"`
	ETag             string           `json:"eTag,omitempty"`
}

// IsDir returns if the DriveItem represents a directory or not
func (d *DriveItem) IsDir() bool {
	return d.Folder != nil || (d.RemoteItem != nil && d.RemoteItem.Folder != nil)
}

// IsRemote returns true if the item is a link to an item in another drive.
func (d *DriveItem) IsRemote() bool {
	return d.RemoteItem != nil && d.RemoteItem.ID != "" &&
		d.RemoteItem.Parent != nil && d.RemoteItem.Parent.DriveID != ""
}

// FillFromRemote copies the folder/file facets of a linked remote item onto
// the DriveItem itself if they are missing, since the API does not always
// include them on the link.
func (d *DriveItem) FillFromRemote() {
	if d.RemoteItem == nil {
		return
	}
	if d.Folder == nil && d.File == nil {
		d.Folder = d.RemoteItem.Folder
		if d.RemoteItem.File != nil {
			d.File = d.RemoteItem.File
			d.Size = d.RemoteItem.Size
		}
	}
}

// ModTimeUnix returns the modification time as a unix uint64 time
func (d *DriveItem) ModTimeUnix() uint64 {
	return uint64(d.ModTime.Unix())
}

// getItem is the internal method used to lookup items
func getItem(path string, auth *Auth) (*DriveItem, error) {
	body, err := Get(path, auth)
	if err != nil {
		return nil, err
	}
	item := &DriveItem{}
	err = json.Unmarshal(body, item)
	if err != nil && bytes.Contains(body, []byte("\"size\":-")) {
		// onedrive for business directories can sometimes have negative sizes,
		// ignore this error
		err = nil
	}
	return item, err
}

// GetItem fetches a DriveItem by ID. ID can also be "root" for the root item.
func GetItem(id string, auth *Auth) (*DriveItem, error) {
	return GetItemDrive("", id, auth)
}

// GetItemDrive fetches a DriveItem by ID from a specific drive. An empty
// driveID refers to the user's own drive.
func GetItemDrive(driveID string, id string, auth *Auth) (*DriveItem, error) {
	return getItem(ItemPath(driveID, id), auth)
}

// GetItemChild fetches the named child of an item.
func GetItemChild(id string, name string, auth *Auth) (*DriveItem, error) {
	return GetItemChildDrive("", id, name, auth)
}

// GetItemChildDrive fetches the named child of an item in a specific drive.
func GetItemChildDrive(driveID string, id string, name string, auth *Auth) (*DriveItem, error) {
	return getItem(
		fmt.Sprintf("%s:/%s", ItemPath(driveID, id), url.PathEscape(name)),
		auth,
	)
}

// GetItemPath fetches a DriveItem by path. Only used in special cases, like for the
// root item.
func GetItemPath(path string, auth *Auth) (*DriveItem, error) {
	return getItem(ResourcePath(path), auth)
}

// GetItemContent retrieves an item's content from the Graph endpoint.
func GetItemContent(id string, auth *Auth) ([]byte, uint64, error) {
	buf := bytes.NewBuffer(make([]byte, 0))
	n, err := GetItemContentStream(id, auth, buf)
	return buf.Bytes(), uint64(n), err
}

// GetItemContentStream is the same as GetItemContent, but writes data to an
// output reader. This function assumes a brand-new io.Writer is used, so
// "output" must be truncated if there is content already in the io.Writer
// prior to use.
func GetItemContentStream(id string, auth *Auth, output io.Writer) (uint64, error) {
	return GetItemContentStreamDrive("", id, auth, output)
}

// GetItemContentStreamDrive is GetItemContentStream for an item in a specific drive.
func GetItemContentStreamDrive(driveID string, id string, auth *Auth, output io.Writer) (uint64, error) {
	// determine the size of the item
	item, err := GetItemDrive(driveID, id, auth)
	if err != nil {
		return 0, err
	}

	const downloadChunkSize = 10 * 1024 * 1024
	downloadURL := ItemPath(driveID, id) + "/content"
	if item.Size <= downloadChunkSize {
		// simple one-shot download
		content, err := Get(downloadURL, auth)
		if err != nil {
			return 0, err
		}
		n, err := output.Write(content)
		return uint64(n), err
	}

	// multipart download
	var n uint64
	for i := 0; i < int(item.Size/downloadChunkSize)+1; i++ {
		start := i * downloadChunkSize
		end := start + downloadChunkSize - 1
		log.Info().
			Str("id", item.ID).
			Str("name", item.Name).
			Msgf("Downloading bytes %d-%d/%d.", start, end, item.Size)
		content, err := Get(downloadURL, auth, Header{
			key:   "Range",
			value: fmt.Sprintf("bytes=%d-%d", start, end),
		})
		if err != nil {
			return n, err
		}
		written, err := output.Write(content)
		n += uint64(written)
		if err != nil {
			return n, err
		}
	}
	log.Info().
		Str("id", item.ID).
		Str("name", item.Name).
		Uint64("size", n).
		Msgf("Download completed!")
	return n, nil
}

// Remove removes a directory or file by ID
func Remove(id string, auth *Auth) error {
	return RemoveDrive("", id, auth)
}

// RemoveDrive removes a directory or file by ID from a specific drive.
func RemoveDrive(driveID string, id string, auth *Auth) error {
	return Delete(ItemPath(driveID, id), auth)
}

// Mkdir creates a directory on the server at the specified parent ID.
func Mkdir(name string, parentID string, auth *Auth) (*DriveItem, error) {
	return MkdirDrive(name, "", parentID, auth)
}

// MkdirDrive creates a directory at the specified parent ID in a specific drive.
func MkdirDrive(name string, driveID string, parentID string, auth *Auth) (*DriveItem, error) {
	// create a new folder on the server
	newFolderPost := DriveItem{
		Name:   name,
		Folder: &Folder{},
	}
	bytePayload, _ := json.Marshal(newFolderPost)
	resp, err := Post(childrenPathID(driveID, parentID), auth, bytes.NewReader(bytePayload))
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(resp, &newFolderPost)
	return &newFolderPost, err
}

// Rename moves and/or renames an item on the server. The itemName and parentID
// arguments correspond to the *new* basename or id of the parent.
func Rename(itemID string, itemName string, parentID string, auth *Auth) error {
	return RenameDrive("", itemID, itemName, parentID, auth)
}

// RenameDrive is Rename for an item in a specific drive. Items cannot be moved
// between drives.
func RenameDrive(driveID string, itemID string, itemName string, parentID string, auth *Auth) error {
	// start creating patch content for server
	// mutex does not need to be initialized since it is never used locally
	patchContent := DriveItem{
		ConflictBehavior: "replace", // overwrite existing content at new location
		Name:             itemName,
		Parent: &DriveItemParent{
			ID: parentID,
		},
	}

	// apply patch to server copy - note that we don't actually care about the
	// response content, only if it returns an error
	jsonPatch, _ := json.Marshal(patchContent)
	_, err := Patch(ItemPath(driveID, itemID), auth, bytes.NewReader(jsonPatch))
	if err != nil && strings.Contains(err.Error(), "resourceModified") {
		// Wait a second, then retry the request. The Onedrive servers sometimes
		// aren't quick enough here if the object has been recently created
		// (<1 second ago).
		time.Sleep(time.Second)
		_, err = Patch(ItemPath(driveID, itemID), auth, bytes.NewReader(jsonPatch))
	}
	return err
}

// only used for parsing
type driveChildren struct {
	Children []*DriveItem `json:"value"`
	NextLink string       `json:"@odata.nextLink"`
}

// this is the internal method that actually fetches an item's children
func getItemChildren(pollURL string, auth *Auth) ([]*DriveItem, error) {
	fetched := make([]*DriveItem, 0)
	for pollURL != "" {
		body, err := Get(pollURL, auth)
		if err != nil {
			return fetched, err
		}
		var pollResult driveChildren
		json.Unmarshal(body, &pollResult)

		// there can be multiple pages of 200 items each (default).
		// continue to next interation if we have an @odata.nextLink value
		fetched = append(fetched, pollResult.Children...)
		pollURL = strings.TrimPrefix(pollResult.NextLink, GraphURL)
	}
	return fetched, nil
}

// GetItemChildren fetches all children of an item denoted by ID.
func GetItemChildren(id string, auth *Auth) ([]*DriveItem, error) {
	return GetItemChildrenDrive("", id, auth)
}

// GetItemChildrenDrive fetches all children of an item in a specific drive.
func GetItemChildrenDrive(driveID string, id string, auth *Auth) ([]*DriveItem, error) {
	return getItemChildren(childrenPathID(driveID, id), auth)
}

type listItems struct {
	Items []struct {
		DriveItem *DriveItem `json:"driveItem"`
	} `json:"value"`
	NextLink string `json:"@odata.nextLink"`
}

// GetShortcuts fetches all shortcuts in the user's drive that point to items in
// other drives, like folders from other SharePoint sites added with "Add
// shortcut to My files". OneDrive for Business does not return these when
// listing a folder's children or through the delta API, they can only be found
// through the drive's underlying SharePoint list.
func GetShortcuts(auth *Auth) ([]*DriveItem, error) {
	shortcuts := make([]*DriveItem, 0)
	pollURL := "/me/drive/list/items?$select=id&$top=999&$expand=driveItem(" +
		"$select=id,name,eTag,lastModifiedDateTime,parentReference,remoteItem)"
	for pollURL != "" {
		body, err := Get(pollURL, auth)
		if err != nil {
			return shortcuts, err
		}
		var page listItems
		// errors are ignored for the same reason as in getItem: folders in
		// OneDrive for Business can have negative sizes
		json.Unmarshal(body, &page)
		for _, item := range page.Items {
			if item.DriveItem != nil && item.DriveItem.IsRemote() &&
				item.DriveItem.Parent != nil && item.DriveItem.Parent.ID != "" {
				shortcuts = append(shortcuts, item.DriveItem)
			}
		}
		pollURL = strings.TrimPrefix(page.NextLink, GraphURL)
	}
	return shortcuts, nil
}

// GetItemChildrenPath fetches all children of an item denoted by path.
func GetItemChildrenPath(path string, auth *Auth) ([]*DriveItem, error) {
	return getItemChildren(childrenPath(path), auth)
}
