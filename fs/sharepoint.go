package fs

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

// The "SharePoint" folder is a virtual folder in the filesystem root containing
// a folder for every SharePoint site the user has access to, which in turn
// contain the site's document libraries. Neither the "SharePoint" folder nor
// the site folders exist on the server.
const (
	sharePointID         = "sharepoint"
	sharePointName       = "SharePoint"
	sharePointSitePrefix = "sharepoint:"
	// the root folders of all libraries of a site share the same ID, so the
	// libraries are cached under an ID of their own
	sharePointLibraryPrefix = "sharepoint-lib:"
)

// libraries every site has that are of no interest to users
var hiddenLibraries = map[string]bool{
	"style library":       true,
	"formservertemplates": true,
	"siteassets":          true,
	"teams wiki data":     true,
}

type spLibrary struct {
	name    string
	driveID string
}

type spSite struct {
	id        string
	name      string
	libraries []spLibrary
}

// isVirtualID returns true for the IDs of folders that do not exist on the
// server, and in which items can therefore not be created, deleted or moved.
func isVirtualID(id string) bool {
	return id == sharePointID || strings.HasPrefix(id, sharePointSitePrefix)
}

// insertSharePoint adds the virtual "SharePoint" folder to the root of the
// filesystem. The root's children must already have been fetched, otherwise the
// root would appear to contain only this folder.
func (f *Filesystem) insertSharePoint(auth *graph.Auth) {
	if existing, _ := f.GetChild(f.root, sharePointName, auth); existing != nil &&
		existing.ID() != sharePointID {
		log.Warn().Msgf("An item named %q already exists in the root of the drive, "+
			"not showing SharePoint sites.", sharePointName)
		return
	}
	f.InsertID(sharePointID, NewInodeDriveItem(virtualFolder(sharePointID, sharePointName, f.root)))
}

func virtualFolder(id string, name string, parentID string) *graph.DriveItem {
	now := time.Now()
	return &graph.DriveItem{
		ID:      id,
		Name:    name,
		ModTime: &now,
		Parent:  &graph.DriveItemParent{ID: parentID},
		Folder:  &graph.Folder{},
	}
}

// virtualChildren fetches the children of the "SharePoint" folder or of a site
// folder inside of it.
func (f *Filesystem) virtualChildren(id string, auth *graph.Auth) ([]*graph.DriveItem, error) {
	sites, err := f.sharePointSites(id == sharePointID, auth)
	if err != nil {
		return nil, err
	}
	items := make([]*graph.DriveItem, 0)
	if id == sharePointID {
		for _, site := range sites {
			items = append(items, virtualFolder(site.id, site.name, sharePointID))
		}
		return items, nil
	}

	site, exists := sites[id]
	if !exists {
		return items, nil
	}
	for _, library := range site.libraries {
		root, err := graph.GetItemDrive(library.driveID, "root", auth)
		if err != nil {
			log.Warn().Err(err).
				Str("site", site.name).
				Str("library", library.name).
				Str("driveID", library.driveID).
				Msg("Could not fetch root of SharePoint library, skipping it.")
		} else {
			items = append(items, libraryItem(site.id, library, root))
		}
	}
	return items, nil
}

// libraryItem turns the root item of a document library into a link to it
// that can be placed in a site folder.
func libraryItem(siteID string, library spLibrary, root *graph.DriveItem) *graph.DriveItem {
	rootID := root.ID
	root.ID = sharePointLibraryPrefix + library.driveID
	root.Name = library.name
	root.Parent = &graph.DriveItemParent{ID: siteID}
	root.Folder = &graph.Folder{}
	root.File = nil
	root.RemoteItem = &graph.RemoteItem{
		ID:     rootID,
		Name:   library.name,
		Folder: root.Folder,
		Parent: &graph.DriveItemParent{
			DriveID:   library.driveID,
			DriveType: graph.DriveTypeSharepoint,
		},
	}
	return root
}

// sharePointSites returns the SharePoint sites the user has access to, fetching
// them if they are not known yet or a refresh was requested.
func (f *Filesystem) sharePointSites(refresh bool, auth *graph.Auth) (map[string]spSite, error) {
	f.sharePointM.Lock()
	sites := f.sharePoint
	f.sharePointM.Unlock()
	if sites != nil && !refresh {
		return sites, nil
	}

	libraries, err := graph.SearchLibraries(auth)
	if err != nil {
		return nil, err
	}
	sites = make(map[string]spSite)
	for _, site := range groupLibraries(libraries) {
		sites[site.id] = site
	}
	f.sharePointM.Lock()
	f.sharePoint = sites
	f.sharePointM.Unlock()
	return sites, nil
}

// groupLibraries groups document libraries by the SharePoint site they belong
// to and works out sensible folder names for both. Libraries outside of
// SharePoint sites (like personal OneDrives) and system libraries are skipped.
func groupLibraries(libraries []graph.SharePointLibrary) []spSite {
	type siteInfo struct {
		urlName   string
		prefixes  map[string]int
		libraries []graph.SharePointLibrary
	}
	infos := make(map[string]*siteInfo)
	keys := make([]string, 0)
	for _, library := range libraries {
		u, err := url.Parse(library.WebURL)
		segments := []string{}
		if err == nil {
			segments = strings.Split(strings.Trim(u.Path, "/"), "/")
		}
		isSite := len(segments) >= 3 && library.DriveID != "" &&
			(strings.EqualFold(segments[0], "sites") || strings.EqualFold(segments[0], "teams"))
		if isSite {
			key := strings.ToLower(u.Host + "/" + segments[0] + "/" + segments[1])
			info, exists := infos[key]
			if !exists {
				info = &siteInfo{urlName: segments[1], prefixes: make(map[string]int)}
				infos[key] = info
				keys = append(keys, key)
			}
			if i := strings.LastIndex(library.Name, " - "); i > 0 {
				info.prefixes[library.Name[:i]]++
			}
			if !hiddenLibraries[strings.ToLower(segments[2])] {
				info.libraries = append(info.libraries, library)
			}
		}
	}

	sites := make([]spSite, 0, len(keys))
	siteNames := make(map[string]int)
	for _, key := range keys {
		info := infos[key]
		if len(info.libraries) > 0 {
			name := info.urlName
			count := 0
			for prefix, n := range info.prefixes {
				if n > count || (n == count && prefix < name) {
					name, count = prefix, n
				}
			}
			site := spSite{id: sharePointSitePrefix + key, name: sanitizeName(name)}
			siteNames[strings.ToLower(site.name)]++

			libraryNames := make(map[string]int)
			for _, library := range info.libraries {
				libraryName := library.Name
				if strings.HasPrefix(libraryName, name+" - ") {
					libraryName = strings.TrimPrefix(libraryName, name+" - ")
				} else if i := strings.LastIndex(libraryName, " - "); i > 0 {
					libraryName = libraryName[i+3:]
				}
				libraryName = sanitizeName(libraryName)
				libraryNames[strings.ToLower(libraryName)]++
				if n := libraryNames[strings.ToLower(libraryName)]; n > 1 {
					libraryName = fmt.Sprintf("%s (%d)", libraryName, n)
				}
				site.libraries = append(site.libraries, spLibrary{
					name:    libraryName,
					driveID: library.DriveID,
				})
			}
			sort.Slice(site.libraries, func(i, j int) bool {
				return site.libraries[i].name < site.libraries[j].name
			})
			sites = append(sites, site)
			infos[key].urlName = sanitizeName(info.urlName)
		}
	}

	// sites with the same name are told apart by their URL
	for i := range sites {
		if siteNames[strings.ToLower(sites[i].name)] > 1 {
			key := strings.TrimPrefix(sites[i].id, sharePointSitePrefix)
			sites[i].name = fmt.Sprintf("%s (%s)", sites[i].name, infos[key].urlName)
		}
	}
	sort.Slice(sites, func(i, j int) bool { return sites[i].name < sites[j].name })
	return sites
}

// sanitizeName makes a name usable as a file name.
func sanitizeName(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "/", "-"))
	if name == "" || name == "." || name == ".." {
		return "_"
	}
	return name
}
