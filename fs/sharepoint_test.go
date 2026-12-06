package fs

import (
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/jstaf/onedriver/fs/graph"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGroupLibraries(t *testing.T) {
	t.Parallel()
	lib := func(id, name, url string) graph.SharePointLibrary {
		return graph.SharePointLibrary{DriveID: id, Name: name, WebURL: url}
	}
	sites := groupLibraries([]graph.SharePointLibrary{
		lib("d1", "WIE Tenders - Documents", "https://x.sharepoint.com/sites/WIETenders/Shared%20Documents/Forms/AllItems.aspx"),
		lib("d2", "WIE Tenders - Site Assets", "https://x.sharepoint.com/sites/WIETenders/SiteAssets/Forms/AllItems.aspx"),
		lib("d3", "WIE Tenders - Agent/Assets", "https://x.sharepoint.com/sites/WIETenders/AgentAssets/Forms/AllItems.aspx"),
		lib("d4", "Documents", "https://x.sharepoint.com/sites/QMS/Shared%20Documents/Forms/AllItems.aspx"),
		lib("d5", "Only System - Style Library", "https://x.sharepoint.com/sites/Sys/Style%20Library/Forms/AllItems.aspx"),
		lib("d6", "Leo - Documents", "https://x-my.sharepoint.com/personal/leo/Documents/Forms/AllItems.aspx"),
		lib("d7", "Team - Documents", "https://x.sharepoint.com/teams/A/Shared%20Documents/Forms/AllItems.aspx"),
		lib("d8", "Team - Documents", "https://x.sharepoint.com/teams/B/Shared%20Documents/Forms/AllItems.aspx"),
	})
	require.Len(t, sites, 4)
	assert.Equal(t, "QMS", sites[0].name)
	assert.Equal(t, []spLibrary{{name: "Documents", driveID: "d4"}}, sites[0].libraries)
	assert.Equal(t, "Team (A)", sites[1].name)
	assert.Equal(t, "Team (B)", sites[2].name)
	assert.Equal(t, "WIE Tenders", sites[3].name)
	assert.Equal(t, []spLibrary{
		{name: "Agent-Assets", driveID: "d3"},
		{name: "Documents", driveID: "d1"},
	}, sites[3].libraries)
}

func TestSharePointFolderIsReadOnly(t *testing.T) {
	t.Parallel()
	f := newOfflineTestFS(t)
	now := time.Now()
	f.InsertChild("root-id", NewInodeDriveItem(&graph.DriveItem{
		ID: "doc-id", Name: "doc.txt", ModTime: &now, File: &graph.File{},
	}))
	f.insertSharePoint(nil)
	site := virtualFolder(sharePointSitePrefix+"x/sites/a", "A", sharePointID)
	sp := f.GetID(sharePointID)
	sp.children = make([]string, 0)
	f.InsertChild(sharePointID, NewInodeDriveItem(site))
	f.GetID(site.ID).children = make([]string, 0)
	// the root folders of all libraries of a site have the same ID
	f.InsertChild(site.ID, NewInodeDriveItem(libraryItem(site.ID,
		spLibrary{name: "Documents", driveID: "site-drive"},
		&graph.DriveItem{ID: "lib-root", ModTime: &now})))
	f.InsertChild(site.ID, NewInodeDriveItem(libraryItem(site.ID,
		spLibrary{name: "Assets", driveID: "assets-drive"},
		&graph.DriveItem{ID: "lib-root", ModTime: &now})))

	children, err := f.GetChildrenID(site.ID, nil)
	require.NoError(t, err)
	require.Len(t, children, 2)
	library := children["documents"]
	require.NotNil(t, library)
	driveID, targetID := library.Target()
	assert.Equal(t, "site-drive", driveID)
	assert.Equal(t, "lib-root", targetID)
	driveID, _ = children["assets"].Target()
	assert.Equal(t, "assets-drive", driveID)

	// items created in a library go to the library's drive
	file := NewInode("new.txt", 0644, library)
	f.InsertChild(library.ID(), file)
	assert.Equal(t, library.ID(), file.ParentID())
	driveID, parentID := f.apiParent(file)
	assert.Equal(t, "site-drive", driveID)
	assert.Equal(t, "lib-root", parentID)
	session, err := f.newUploadSession(file, &[]byte{})
	require.NoError(t, err)
	assert.Equal(t, "site-drive", session.DriveID)
	assert.Equal(t, "lib-root", session.ParentID)

	f.offline = false
	spNode := sp.NodeID()
	siteNode := f.GetID(site.ID).NodeID()
	assert.Equal(t, fuse.EPERM, f.Unlink(nil, &fuse.InHeader{NodeId: siteNode}, "Documents"))
	assert.Equal(t, fuse.EPERM, f.Unlink(nil, &fuse.InHeader{NodeId: spNode}, "A"))
	assert.Equal(t, fuse.EPERM, f.Mknod(nil, &fuse.MknodIn{
		InHeader: fuse.InHeader{NodeId: siteNode}}, "new.txt", &fuse.EntryOut{}))
	assert.Equal(t, fuse.EPERM, f.Mkdir(nil, &fuse.MkdirIn{
		InHeader: fuse.InHeader{NodeId: spNode}}, "new", &fuse.EntryOut{}))
	assert.Equal(t, fuse.EPERM, f.Rename(nil, &fuse.RenameIn{
		InHeader: fuse.InHeader{NodeId: siteNode}, Newdir: 1}, "Documents", "Documents"))
	f.offline = true
}
