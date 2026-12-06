// these tests are independent of the mounted fs
package fs

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestRootGet(t *testing.T) {
	t.Parallel()
	cache := NewFilesystem(auth, filepath.Join(testDBLoc, "test_root_get"))
	root, err := cache.GetPath("/", auth)
	require.NoError(t, err)
	assert.Equal(t, "/", root.Path(), "Root path did not resolve correctly.")
}

func TestRootChildrenUpdate(t *testing.T) {
	t.Parallel()
	cache := NewFilesystem(auth, filepath.Join(testDBLoc, "test_root_children_update"))
	children, err := cache.GetChildrenPath("/", auth)
	require.NoError(t, err)

	if _, exists := children["documents"]; !exists {
		t.Fatal("Could not find documents folder.")
	}
}

func TestSubdirGet(t *testing.T) {
	t.Parallel()
	cache := NewFilesystem(auth, filepath.Join(testDBLoc, "test_subdir_get"))
	documents, err := cache.GetPath("/Documents", auth)
	require.NoError(t, err)
	assert.Equal(t, "Documents", documents.Name(), "Failed to fetch \"/Documents\".")
}

func TestSubdirChildrenUpdate(t *testing.T) {
	t.Parallel()
	cache := NewFilesystem(auth, filepath.Join(testDBLoc, "test_subdir_children_update"))
	children, err := cache.GetChildrenPath("/Documents", auth)
	require.NoError(t, err)

	if _, exists := children["documents"]; exists {
		fmt.Println("Documents directory found inside itself. " +
			"Likely the cache did not traverse correctly.\n\nChildren:")
		for key := range children {
			fmt.Println(key)
		}
		t.FailNow()
	}
}

func TestSamePointer(t *testing.T) {
	t.Parallel()
	cache := NewFilesystem(auth, filepath.Join(testDBLoc, "test_same_pointer"))
	item, _ := cache.GetPath("/Documents", auth)
	item2, _ := cache.GetPath("/Documents", auth)
	if item != item2 {
		t.Fatalf("Pointers to cached items do not match: %p != %p\n", item, item2)
	}
	assert.NotNil(t, item)
}

// newOfflineTestFS creates a filesystem that never talks to the API, rooted at
// an item in drive "me".
func newOfflineTestFS(t *testing.T) *Filesystem {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "test.db"), 0600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	db.Update(func(tx *bolt.Tx) error {
		tx.CreateBucketIfNotExists(bucketMetadata)
		return nil
	})
	f := &Filesystem{db: db, driveID: "me", offline: true, root: "root-id"}
	f.uploads = NewUploadManager(time.Hour, db, f, nil)
	now := time.Now()
	f.InsertID("root-id", NewInodeDriveItem(&graph.DriveItem{
		ID: "root-id", Name: "root", Folder: &graph.Folder{}, ModTime: &now,
		Parent: &graph.DriveItemParent{DriveID: "me"},
	}))
	return f
}

// Children of a folder linked from another drive reference the link locally,
// but the linked item when talking to the API.
func TestRemoteFolderLink(t *testing.T) {
	t.Parallel()
	f := newOfflineTestFS(t)
	now := time.Now()
	f.InsertChild("root-id", NewInodeDriveItem(&graph.DriveItem{
		ID: "link-id", Name: "Site Docs", ModTime: &now,
		Parent: &graph.DriveItemParent{ID: "root-id", DriveID: "me"},
		RemoteItem: &graph.RemoteItem{
			ID: "remote-id", Folder: &graph.Folder{},
			Parent: &graph.DriveItemParent{DriveID: "site-drive"},
		},
	}))

	link := f.GetID("link-id")
	require.NotNil(t, link)
	assert.True(t, link.IsDir())
	driveID, targetID := link.Target()
	assert.Equal(t, "site-drive", driveID)
	assert.Equal(t, "remote-id", targetID)
	assert.Equal(t, "", f.apiDrive(link.DriveID()))
	assert.Equal(t, "site-drive", f.apiDrive(driveID))

	// locally created items are created inside the remote drive
	child := NewInode("new.txt", 0644, link)
	assert.Equal(t, "site-drive", child.DriveID())
	assert.Equal(t, "link-id", child.ParentID())
	f.InsertChild("link-id", child)
	driveID, parentID := f.apiParent(child)
	assert.Equal(t, "site-drive", driveID)
	assert.Equal(t, "remote-id", parentID)
	children, err := f.GetChildrenID("link-id", nil)
	require.NoError(t, err)
	assert.Contains(t, children, "new.txt")

	// server-side listing of the remote folder adds and deletes items
	f.applyRemoteListing("link-id", f.childSnapshot("link-id"), []*graph.DriveItem{{
		ID: "remote-child", Name: "a.txt", ModTime: &now, File: &graph.File{},
		Parent: &graph.DriveItemParent{ID: "remote-id", DriveID: "site-drive"},
	}})
	require.NotNil(t, f.GetID("remote-child"))
	assert.Equal(t, "link-id", f.GetID("remote-child").ParentID())
	assert.Contains(t, f.remoteTargets(), remoteTarget{
		inodeID: "link-id", driveID: "site-drive", targetID: "remote-id", isDir: true,
	})

	// items that appeared after the snapshot was taken must not be deleted
	f.applyRemoteListing("link-id", map[string]bool{}, []*graph.DriveItem{})
	require.NotNil(t, f.GetID("remote-child"))

	f.applyRemoteListing("link-id", f.childSnapshot("link-id"), []*graph.DriveItem{})
	assert.Nil(t, f.GetID("remote-child"))
	assert.NotNil(t, f.GetID(child.ID()), "local-only items must survive polling")
}

// Changes to files linked from other drives are not reported by the delta API
// and are picked up by polling the linked file instead.
func TestRemoteFileLink(t *testing.T) {
	t.Parallel()
	f := newOfflineTestFS(t)
	then := time.Now().Add(-time.Hour)
	f.InsertChild("root-id", NewInodeDriveItem(&graph.DriveItem{
		ID: "link-id", Name: "report.docx", ModTime: &then,
		Parent: &graph.DriveItemParent{ID: "root-id", DriveID: "me"},
		RemoteItem: &graph.RemoteItem{
			ID: "remote-id", Size: 1,
			File:   &graph.File{Hashes: graph.Hashes{QuickXorHash: "old"}},
			Parent: &graph.DriveItemParent{DriveID: "site-drive"},
		},
	}))
	assert.Equal(t, []remoteTarget{{
		inodeID: "link-id", driveID: "site-drive", targetID: "remote-id",
	}}, f.remoteTargets())

	now := time.Now()
	f.applyRemoteFile("link-id", &graph.DriveItem{
		ID: "remote-id", Name: "Report (site copy).docx", ModTime: &now, Size: 2,
		ETag: "new-etag", File: &graph.File{Hashes: graph.Hashes{QuickXorHash: "new"}},
		Parent: &graph.DriveItemParent{ID: "site-folder", DriveID: "site-drive"},
	})
	link := f.GetID("link-id")
	assert.Equal(t, "report.docx", link.Name())
	assert.Equal(t, "root-id", link.ParentID())
	assert.Equal(t, uint64(2), link.Size())
	assert.True(t, link.VerifyChecksum("new"))
}

// OneDrive for Business does not list shortcuts to other drives as children of
// their folder, so they are fetched separately and merged into listings.
func TestShortcuts(t *testing.T) {
	t.Parallel()
	f := newOfflineTestFS(t)
	now := time.Now()
	f.InsertChild("root-id", NewInodeDriveItem(&graph.DriveItem{
		ID: "doc-id", Name: "doc.txt", ModTime: &now, File: &graph.File{},
	}))
	shortcut := func(name string) *graph.DriveItem {
		return &graph.DriveItem{
			ID: "shortcut-id", Name: name, ModTime: &now,
			Parent: &graph.DriveItemParent{ID: "root-id", DriveID: "me"},
			RemoteItem: &graph.RemoteItem{
				ID: "remote-id", Folder: &graph.Folder{},
				Parent: &graph.DriveItemParent{DriveID: "site-drive"},
			},
		}
	}
	f.shortcuts = map[string]*graph.DriveItem{"shortcut-id": shortcut("Site Docs")}

	listing := f.withShortcuts("root-id", []*graph.DriveItem{{ID: "doc-id"}})
	require.Len(t, listing, 2)
	assert.Equal(t, "shortcut-id", listing[1].ID)
	assert.Len(t, f.withShortcuts("other-folder", nil), 0)
	assert.Len(t, f.withShortcuts("root-id", listing), 2, "no duplicates")

	// root was already listed, so the shortcut must be added to it
	f.applyShortcuts(nil)
	children, err := f.GetChildrenID("root-id", nil)
	require.NoError(t, err)
	require.Contains(t, children, "site docs")
	assert.True(t, children["site docs"].IsDir())
	assert.Equal(t, "remote-id", f.GetID("shortcut-id").remoteTargetID())

	previous := f.shortcuts
	f.shortcuts = map[string]*graph.DriveItem{"shortcut-id": shortcut("Renamed")}
	f.applyShortcuts(previous)
	children, _ = f.GetChildrenID("root-id", nil)
	assert.Contains(t, children, "renamed")
	assert.NotContains(t, children, "site docs")

	previous = f.shortcuts
	f.shortcuts = map[string]*graph.DriveItem{}
	f.applyShortcuts(previous)
	children, _ = f.GetChildrenID("root-id", nil)
	assert.NotContains(t, children, "renamed")
	assert.Contains(t, children, "doc.txt")
	assert.Nil(t, f.GetID("shortcut-id"))
}
