// Package pintest mounts the filesystem against a fake OneDrive server, so that
// offline pinning can be tested without a Microsoft account or network access.
package pintest

import (
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	odfs "github.com/jstaf/onedriver/fs"
	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type drive struct {
	sync.Mutex
	url     string
	items   map[string]*graph.DriveItem
	content map[string]string
	deltas  []*graph.DriveItem
	edits   int
}

func (d *drive) add(id, parent, name string, content *string) {
	d.Lock()
	defer d.Unlock()
	// timestamps are compared to the second, so give every edit a later one
	d.edits++
	now := time.Now().Add(time.Duration(d.edits) * time.Second)
	item := &graph.DriveItem{
		ID: id, Name: name, ModTime: &now, ETag: id + now.String(),
		Parent: &graph.DriveItemParent{ID: parent, DriveType: "personal"},
	}
	if content == nil {
		item.Folder = &graph.Folder{}
	} else {
		data := []byte(*content)
		item.Size = uint64(len(data))
		item.File = &graph.File{Hashes: graph.Hashes{QuickXorHash: graph.QuickXORHash(&data)}}
		d.content[id] = *content
	}
	d.items[id] = item
	d.deltas = append(d.deltas, item)
}

func (d *drive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.Lock()
	defer d.Unlock()
	reply := func(v interface{}) { json.NewEncoder(w).Encode(v) }
	path := r.URL.Path

	switch {
	case path == "/me/drive/root":
		reply(d.items["root-id"])
	case path == "/me/drive/root/delta" || path == "/delta":
		changes := d.deltas
		if r.URL.Query().Get("token") == "latest" {
			changes = nil
		}
		d.deltas = nil
		reply(map[string]interface{}{"value": changes, "@odata.deltaLink": d.url + "/delta"})
	case strings.HasPrefix(path, "/me/drive/items/"):
		parts := strings.Split(strings.TrimPrefix(path, "/me/drive/items/"), "/")
		item, ok := d.items[parts[0]]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":{"code":"itemNotFound"}}`)
			return
		}
		switch {
		case len(parts) == 1:
			reply(item)
		case parts[1] == "content":
			io.WriteString(w, d.content[parts[0]])
		case parts[1] == "children":
			children := []*graph.DriveItem{}
			for _, child := range d.items {
				if child.Parent.ID == parts[0] {
					children = append(children, child)
				}
			}
			reply(map[string]interface{}{"value": children})
		}
	default:
		w.WriteHeader(400)
	}
}

func text(s string) *string { return &s }

// mount serves a filesystem using the given cache and returns its mountpoint
func mount(t *testing.T, cache string) (string, *odfs.Filesystem) {
	auth := &graph.Auth{AccessToken: "test", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	filesystem := odfs.NewFilesystem(auth, cache)
	mountpoint := t.TempDir()
	server, err := fuse.NewServer(filesystem, mountpoint, &fuse.MountOptions{
		Name: "onedriver", FsName: "onedriver",
	})
	require.NoError(t, err)
	go server.Serve()
	require.NoError(t, server.WaitMount())
	t.Cleanup(func() { server.Unmount() })
	go filesystem.DeltaLoop(200 * time.Millisecond)
	go filesystem.PinLoop(200 * time.Millisecond)
	return mountpoint, filesystem
}

func xattr(path, name string) string {
	buf := make([]byte, 256)
	n, err := syscall.Getxattr(path, name, buf)
	if err != nil {
		return err.Error()
	}
	return string(buf[:n])
}

func eventually(t *testing.T, path, want string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		return xattr(path, odfs.XattrStatus) == want
	}, 10*time.Second, 100*time.Millisecond, "status of %s is %q", path, xattr(path, odfs.XattrStatus))
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if assert.NoError(t, err) {
		assert.Equal(t, want, string(got))
	}
}

func copyDir(t *testing.T, from, to string) {
	require.NoError(t, filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(to, strings.TrimPrefix(path, from))
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0600)
	}))
}

func TestPinnedFoldersWorkOffline(t *testing.T) {
	zerolog.SetGlobalLevel(zerolog.Disabled)
	d := &drive{items: map[string]*graph.DriveItem{}, content: map[string]string{}}
	d.add("root-id", "", "root", nil)
	d.add("trash", "root-id", ".Trash-"+strconv.Itoa(os.Getuid()), nil)
	d.add("docs", "root-id", "Documents", nil)
	d.add("sub", "docs", "Sub", nil)
	d.add("a", "docs", "a.txt", text("first file"))
	d.add("b", "sub", "b.txt", text("nested file"))
	d.add("other", "root-id", "other.txt", text("not pinned"))

	server := httptest.NewServer(d)
	d.url = server.URL
	graph.GraphURL = server.URL

	cache := filepath.Join(t.TempDir(), "cache")
	mnt, _ := mount(t, cache)
	docs := filepath.Join(mnt, "Documents")

	entries, err := os.ReadDir(mnt)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	assert.Equal(t, "0", xattr(docs, odfs.XattrPinned))

	require.NoError(t, syscall.Setxattr(docs, odfs.XattrPinned, []byte("1"), 0))
	eventually(t, docs, "pinned, 2 of 2 files available offline")
	assert.Equal(t, "1", xattr(filepath.Join(docs, "Sub", "b.txt"), odfs.XattrPinned))
	assert.Equal(t, "not pinned, 0 of 1 files available offline",
		xattr(filepath.Join(mnt, "other.txt"), odfs.XattrStatus))
	assert.Equal(t, syscall.EBUSY,
		syscall.Setxattr(filepath.Join(docs, "a.txt"), odfs.XattrPinned, []byte("0"), 0))

	// changes made on the server are downloaded again, new files included
	d.add("a", "docs", "a.txt", text("first file, edited on the web"))
	d.add("c", "sub", "c.txt", text("added later"))
	assert.Eventually(t, func() bool {
		data, err := os.ReadFile(filepath.Join(cache, "content", "a"))
		_, errC := os.Stat(filepath.Join(cache, "content", "c"))
		return err == nil && errC == nil && string(data) == "first file, edited on the web"
	}, 10*time.Second, 100*time.Millisecond)
	eventually(t, docs, "pinned, 3 of 3 files available offline")

	// let the metadata be saved, then pull the plug
	time.Sleep(time.Second)
	server.Close()
	time.Sleep(time.Second)

	check := func(mnt string) {
		docs := filepath.Join(mnt, "Documents")
		assertContent(t, filepath.Join(docs, "a.txt"), "first file, edited on the web")
		assertContent(t, filepath.Join(docs, "Sub", "b.txt"), "nested file")
		assertContent(t, filepath.Join(docs, "Sub", "c.txt"), "added later")
		_, err := os.ReadFile(filepath.Join(mnt, "other.txt"))
		assert.Error(t, err, "unpinned files were never downloaded")
	}
	check(mnt)

	// and the same after a restart with no network
	restarted := filepath.Join(t.TempDir(), "cache")
	copyDir(t, cache, restarted)
	mnt2, _ := mount(t, restarted)
	check(mnt2)
	assert.Equal(t, "1", xattr(filepath.Join(mnt2, "Documents"), odfs.XattrPinned))
}
