package fs

// Pinning keeps files and folders available offline. A pinned item (and, for a
// folder, everything below it) is listed and downloaded in the background, and
// downloaded again whenever it changes on the server.

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
	bolt "go.etcd.io/bbolt"
)

var bucketPins = []byte("pins")

const (
	// how long to wait before retrying a download that failed
	pinRetryDelay = 10 * time.Minute
	// prefix for partial downloads in the content directory
	pinTempPrefix = "pin-tmp-"
)

// verifiedContent remembers which version of a file is in the on-disk cache, so
// unchanged files do not have to be hashed again on every pass.
type verifiedContent struct {
	hash string
	size int64
}

type pinner struct {
	sync.Mutex
	pins     map[string]bool // IDs the user pinned
	listed   map[string]bool // folders listed from the server since going online
	verified map[string]verifiedContent
	failed   map[string]time.Time
	wake     chan struct{}
}

func newPinner(db *bolt.DB) *pinner {
	p := &pinner{
		pins:     make(map[string]bool),
		listed:   make(map[string]bool),
		verified: make(map[string]verifiedContent),
		failed:   make(map[string]time.Time),
		wake:     make(chan struct{}, 1),
	}
	db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketPins)
		if err != nil {
			return err
		}
		return b.ForEach(func(k, _ []byte) error {
			p.pins[string(k)] = true
			return nil
		})
	})
	return p
}

func (p *pinner) ids() []string {
	p.Lock()
	defer p.Unlock()
	ids := make([]string, 0, len(p.pins))
	for id := range p.pins {
		ids = append(ids, id)
	}
	return ids
}

func (p *pinner) isDirect(id string) bool {
	p.Lock()
	defer p.Unlock()
	return p.pins[id]
}

func (p *pinner) wakeUp() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// pinSource returns the ID of the pinned item that covers the given inode (the
// inode itself or one of its parents), or "" if it is not pinned.
func (f *Filesystem) pinSource(inode *Inode) string {
	seen := make(map[string]bool)
	for inode != nil {
		id := inode.ID()
		if seen[id] {
			break
		}
		seen[id] = true
		if f.pins.isDirect(id) {
			return id
		}
		parentID := inode.ParentID()
		if parentID == "" {
			break
		}
		inode = f.GetID(parentID)
	}
	return ""
}

// Pin marks an item to be kept available offline.
func (f *Filesystem) Pin(id string) error {
	if isLocalID(id) {
		return errors.New("item has not been uploaded yet")
	}
	err := f.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketPins).Put([]byte(id), []byte("1"))
	})
	if err != nil {
		return err
	}
	f.pins.Lock()
	f.pins.pins[id] = true
	f.pins.failed = make(map[string]time.Time)
	f.pins.Unlock()
	f.pins.wakeUp()
	return nil
}

// Unpin stops keeping an item up to date. Content already downloaded stays in
// the cache.
func (f *Filesystem) Unpin(id string) error {
	err := f.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketPins).Delete([]byte(id))
	})
	if err != nil {
		return err
	}
	f.pins.Lock()
	delete(f.pins.pins, id)
	f.pins.Unlock()
	return nil
}

// PinLoop downloads pinned items. It should be run as a goroutine.
func (f *Filesystem) PinLoop(interval time.Duration) {
	f.removePartialDownloads()
	for {
		f.SyncPinned()
		select {
		case <-f.pins.wake:
		case <-time.After(interval):
		}
	}
}

func (f *Filesystem) removePartialDownloads() {
	entries, err := os.ReadDir(f.content.directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), pinTempPrefix) {
			os.Remove(f.content.contentPath(entry.Name()))
		}
	}
}

// SyncPinned makes one pass over all pinned items.
func (f *Filesystem) SyncPinned() {
	if f.IsOffline() {
		// list everything again once we are back online
		f.pins.Lock()
		f.pins.listed = make(map[string]bool)
		f.pins.Unlock()
		return
	}

	changed := false
	for _, id := range f.pins.ids() {
		ok, err := f.listAncestors(id)
		if err != nil {
			if strings.Contains(err.Error(), "HTTP 404") {
				log.Info().Str("id", id).Msg("Pinned item no longer exists, unpinning.")
				f.Unpin(id)
				continue
			}
			log.Warn().Err(err).Str("id", id).Msg("Could not locate pinned item.")
			continue
		}
		if !ok {
			continue
		}
		if f.syncItem(id, id, &changed) != nil {
			break // went offline
		}
	}
	if changed && !f.IsOffline() {
		// so that pinned folders can be browsed after an offline restart
		f.SerializeAll()
	}
}

// listAncestors lists every folder between the root and a pinned item, so that
// the item can be reached while offline. Returns false if it could not be found.
func (f *Filesystem) listAncestors(id string) (bool, error) {
	f.pins.Lock()
	done := f.pins.listed["ancestors:"+id]
	f.pins.Unlock()
	if done || id == f.root {
		return f.GetID(id) != nil, nil
	}

	// ask the server where the item is now, it may have moved
	var chain []string // parent first, root last
	for current := id; current != f.root; {
		item, err := graph.GetItem(current, f.auth)
		if err != nil {
			return false, err
		}
		if item.Parent == nil || item.Parent.ID == "" {
			break
		}
		current = item.Parent.ID
		chain = append(chain, current)
	}
	for i := len(chain) - 1; i >= 0; i-- {
		if f.GetID(chain[i]) == nil {
			return false, nil
		}
		if err := f.refreshChildren(chain[i]); err != nil {
			return false, err
		}
	}

	f.pins.Lock()
	f.pins.listed["ancestors:"+id] = true
	f.pins.Unlock()
	return f.GetID(id) != nil, nil
}

// syncItem downloads an item and everything below it. Only returns an error if
// the pass should be abandoned because we are offline.
func (f *Filesystem) syncItem(id string, pin string, changed *bool) error {
	if f.IsOffline() {
		return errors.New("offline")
	}
	if !f.pins.isDirect(pin) {
		return nil // unpinned while we were working
	}
	inode := f.GetID(id)
	if inode == nil {
		return nil
	}

	if !inode.IsDir() {
		f.pins.Lock()
		retryAt := f.pins.failed[id]
		f.pins.Unlock()
		if time.Now().Before(retryAt) {
			return nil
		}
		downloaded, err := f.download(inode)
		if err != nil {
			if graph.IsOffline(err) {
				return err
			}
			log.Error().Err(err).Str("id", id).Str("path", inode.Path()).
				Msg("Could not download pinned file.")
			f.pins.Lock()
			f.pins.failed[id] = time.Now().Add(pinRetryDelay)
			f.pins.Unlock()
		}
		*changed = *changed || downloaded
		return nil
	}

	f.pins.Lock()
	listed := f.pins.listed[id]
	f.pins.Unlock()
	if !listed {
		if err := f.refreshChildren(id); err != nil {
			if graph.IsOffline(err) {
				return err
			}
			log.Error().Err(err).Str("id", id).Str("path", inode.Path()).
				Msg("Could not list pinned folder.")
			return nil
		}
		*changed = true
	}
	for _, childID := range inode.childIDs() {
		if err := f.syncItem(childID, pin, changed); err != nil {
			return err
		}
	}
	return nil
}

func (i *Inode) childIDs() []string {
	i.RLock()
	defer i.RUnlock()
	return append([]string(nil), i.children...)
}

// refreshChildren replaces the cached listing of a folder with the one from the
// server. The normal listing code only fetches a folder once, and cached copies
// loaded from disk can be out of date.
func (f *Filesystem) refreshChildren(id string) error {
	dir := f.GetID(id)
	if dir == nil {
		return errors.New(id + " not found in cache")
	}
	before := make(map[string]bool)
	for _, childID := range dir.childIDs() {
		before[childID] = true
	}

	items, err := graph.GetItemChildren(id, f.auth)
	if err != nil {
		return err
	}

	ids := make([]string, 0, len(items))
	isDir := make(map[string]bool)
	fetched := make(map[string]bool)
	for _, item := range items {
		if child := f.GetID(item.ID); child != nil {
			child.Lock()
			if !child.hasChanges && !f.content.IsOpen(item.ID) {
				child.DriveItem = *item
			}
			child.Unlock()
		} else {
			child = NewInodeDriveItem(item)
			f.InsertNodeID(child)
			f.metadata.Store(item.ID, child)
		}
		ids = append(ids, item.ID)
		fetched[item.ID] = true
		isDir[item.ID] = item.IsDir()
	}

	current := dir.childIDs()
	present := make(map[string]bool)
	for _, childID := range current {
		present[childID] = true
		if fetched[childID] {
			continue
		}
		// keep items created locally, including while we were fetching
		if child := f.GetID(childID); child != nil && (isLocalID(childID) || !before[childID]) {
			ids = append(ids, childID)
			isDir[childID] = child.IsDir()
		}
	}

	// drop anything deleted locally while we were fetching
	kept := make([]string, 0, len(ids))
	var subdirs uint32
	for _, childID := range ids {
		if before[childID] && !present[childID] {
			continue
		}
		kept = append(kept, childID)
		if isDir[childID] {
			subdirs++
		}
	}

	dir.Lock()
	dir.children = kept
	dir.subdir = subdirs
	dir.Unlock()

	f.pins.Lock()
	f.pins.listed[id] = true
	f.pins.Unlock()
	return nil
}

// fileHash returns the expected checksum of a file, or false if the item has no
// downloadable content (OneNote notebooks, the Personal Vault and the like).
func fileHash(inode *Inode) (string, bool) {
	inode.RLock()
	defer inode.RUnlock()
	if inode.DriveItem.File == nil {
		return "", false
	}
	return inode.DriveItem.File.Hashes.QuickXorHash, true
}

// cached reports whether the current version of a file is on disk.
func (f *Filesystem) cached(inode *Inode) bool {
	id := inode.ID()
	if isLocalID(id) || inode.HasChanges() {
		return true // the only copy is the local one
	}
	hash, ok := fileHash(inode)
	if !ok {
		return false
	}
	st, err := os.Stat(f.content.contentPath(id))
	if err != nil {
		return false
	}

	f.pins.Lock()
	known, ok := f.pins.verified[id]
	f.pins.Unlock()
	if ok && known.hash == hash && known.size == st.Size() {
		return true
	}

	file, err := os.Open(f.content.contentPath(id))
	if err != nil {
		return false
	}
	defer file.Close()
	if !strings.EqualFold(graph.QuickXORHashStream(file), hash) {
		return false
	}
	f.pins.Lock()
	f.pins.verified[id] = verifiedContent{hash: hash, size: st.Size()}
	f.pins.Unlock()
	return true
}

// download brings the cached copy of a file up to date. Returns true if anything
// was downloaded.
func (f *Filesystem) download(inode *Inode) (bool, error) {
	id := inode.ID()
	hash, ok := fileHash(inode)
	if !ok || f.content.IsOpen(id) || f.cached(inode) {
		return false, nil
	}

	// download to a temporary file without holding the inode lock, so that
	// browsing stays responsive during large downloads
	temp, err := os.CreateTemp(f.content.directory, pinTempPrefix+"*")
	if err != nil {
		return false, err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()

	if _, err := graph.GetItemContentStream(id, f.auth, temp); err != nil {
		return false, err
	}
	if got := graph.QuickXORHashStream(temp); !strings.EqualFold(got, hash) {
		return false, fmt.Errorf("checksum mismatch: expected %s, got %s", hash, got)
	}

	// Open() holds this lock while it uses the cache file
	inode.Lock()
	defer inode.Unlock()
	if inode.hasChanges || f.content.IsOpen(id) || inode.DriveItem.ID != id {
		return false, nil // in use, try again next pass
	}
	if err := os.Rename(temp.Name(), f.content.contentPath(id)); err != nil {
		return false, err
	}
	log.Info().Str("id", id).Str("name", inode.DriveItem.Name).
		Msg("Downloaded file for offline use.")
	return true, nil
}

// PinStatus describes how much of an item is available offline.
func (f *Filesystem) PinStatus(inode *Inode) string {
	var total, available int
	complete := true
	seen := make(map[string]bool)
	var count func(*Inode)
	count = func(item *Inode) {
		if item == nil || seen[item.ID()] {
			return
		}
		seen[item.ID()] = true
		if !item.IsDir() {
			if _, ok := fileHash(item); ok || isLocalID(item.ID()) {
				total++
				if f.cached(item) {
					available++
				}
			}
			return
		}
		item.RLock()
		unlisted := item.children == nil
		item.RUnlock()
		if unlisted {
			complete = false
		}
		for _, childID := range item.childIDs() {
			count(f.GetID(childID))
		}
	}
	count(inode)

	state := "not pinned"
	if f.pinSource(inode) != "" {
		state = "pinned"
	}
	status := fmt.Sprintf("%s, %d of %d files available offline", state, available, total)
	if !complete {
		status += " (some folders have not been listed yet)"
	}
	return status
}
