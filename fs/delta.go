package fs

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
	bolt "go.etcd.io/bbolt"
)

// DeltaLoop creates a new thread to poll the server for changes and should be
// called as a goroutine
func (f *Filesystem) DeltaLoop(interval time.Duration) {
	log.Trace().Msg("Starting delta goroutine.")
	for { // eva
		// get deltas
		log.Trace().Msg("Fetching deltas from server.")
		pollSuccess := false
		deltas := make(map[string]*graph.DriveItem)
		for {
			incoming, cont, err := f.pollDeltas(f.auth)
			if err != nil {
				// the only thing that should be able to bring the FS out
				// of a read-only state is a successful delta call
				log.Error().Err(err).
					Msg("Error during delta fetch, marking fs as offline.")
				f.Lock()
				f.offline = true
				f.Unlock()
				break
			}

			for _, delta := range incoming {
				// As per the API docs, the last delta received from the server
				// for an item is the one we should use.
				deltas[delta.ID] = delta
			}
			if !cont {
				log.Info().Msgf("Fetched %d deltas.", len(deltas))
				pollSuccess = true
				break
			}
		}

		// now apply deltas
		secondPass := make([]string, 0)
		for _, delta := range deltas {
			err := f.applyDelta(delta)
			// retry deletion of non-empty directories after all other deltas applied
			if err != nil && err.Error() == "directory is non-empty" {
				secondPass = append(secondPass, delta.ID)
			}
		}
		for _, id := range secondPass {
			// failures should explicitly be ignored the second time around as per docs
			f.applyDelta(deltas[id])
		}

		if pollSuccess {
			f.pollShortcuts(f.auth)
			f.pollRemoteFolders(f.auth)
		}

		if !f.IsOffline() {
			f.SerializeAll()
		}

		if pollSuccess {
			f.Lock()
			if f.offline {
				log.Info().Msg("Delta fetch success, marking fs as online.")
			}
			f.offline = false
			f.Unlock()

			f.db.Batch(func(tx *bolt.Tx) error {
				return tx.Bucket(bucketDelta).Put([]byte("deltaLink"), []byte(f.deltaLink))
			})

			// wait until next interval
			time.Sleep(interval)
		} else {
			// shortened duration while offline
			time.Sleep(2 * time.Second)
		}
	}
}

type deltaResponse struct {
	NextLink  string             `json:"@odata.nextLink,omitempty"`
	DeltaLink string             `json:"@odata.deltaLink,omitempty"`
	Values    []*graph.DriveItem `json:"value,omitempty"`
}

// Polls the delta endpoint and return deltas + whether or not to continue
// polling. Does not perform deduplication. Note that changes from the local
// client will actually appear as deltas from the server (there is no
// distinction between local and remote changes from the server's perspective,
// everything is a delta, regardless of where it came from).
func (f *Filesystem) pollDeltas(auth *graph.Auth) ([]*graph.DriveItem, bool, error) {
	resp, err := graph.Get(f.deltaLink, auth)
	if err != nil {
		return make([]*graph.DriveItem, 0), false, err
	}

	page := deltaResponse{}
	json.Unmarshal(resp, &page)

	// If the server does not provide a `@odata.nextLink` item, it means we've
	// reached the end of this polling cycle and should not continue until the
	// next poll interval.
	if page.NextLink != "" {
		f.deltaLink = strings.TrimPrefix(page.NextLink, graph.GraphURL)
		return page.Values, true, nil
	}
	f.deltaLink = strings.TrimPrefix(page.DeltaLink, graph.GraphURL)
	return page.Values, false, nil
}

// applyDelta diagnoses and applies a server-side change to our local state.
// Things we care about (present in the local cache):
// * Deleted items
// * Changed content remotely, but not locally
// * New items in a folder we have locally
func (f *Filesystem) applyDelta(delta *graph.DriveItem) error {
	delta.FillFromRemote()
	id := delta.ID
	name := delta.Name
	parentID := delta.Parent.ID
	ctx := log.With().
		Str("id", id).
		Str("parentID", parentID).
		Str("name", name).
		Logger()
	ctx.Debug().Msg("Applying delta")

	// diagnose and act on what type of delta we're dealing with

	// do we have it at all?
	if parent := f.GetID(parentID); parent == nil {
		// Nothing needs to be applied, item not in cache, so latest copy will
		// be pulled down next time it's accessed.
		ctx.Trace().
			Str("delta", "skip").
			Msg("Skipping delta, item's parent not in cache.")
		return nil
	}

	local := f.GetID(id)

	// was it deleted?
	if delta.Deleted != nil {
		if delta.IsDir() && local != nil && local.HasChildren() {
			// from docs: you should only delete a folder locally if it is empty
			// after syncing all the changes.
			ctx.Warn().Str("delta", "delete").
				Msg("Refusing delta deletion of non-empty folder as per API docs.")
			return errors.New("directory is non-empty")
		}
		ctx.Info().Str("delta", "delete").
			Msg("Applying server-side deletion of item.")
		f.DeleteID(id)
		return nil
	}

	// does the item exist locally? if not, add the delta to the cache under the
	// appropriate parent
	if local == nil {
		// check if we don't have it here first
		local, _ = f.GetChild(parentID, name, nil)
		if local != nil {
			localID := local.ID()
			ctx.Info().
				Str("localID", localID).
				Msg("Local item already exists under different ID.")
			if isLocalID(localID) {
				if err := f.MoveID(localID, id); err != nil {
					ctx.Error().
						Str("localID", localID).
						Err(err).
						Msg("Could not move item to new, nonlocal ID!")
				}
			}
		} else {
			ctx.Info().Str("delta", "create").
				Msg("Creating inode from delta.")
			f.InsertChild(parentID, NewInodeDriveItem(delta))
			return nil
		}
	}

	// was the item moved?
	localName := local.Name()
	if local.ParentID() != parentID || local.Name() != name {
		log.Info().
			Str("parent", local.ParentID()).
			Str("name", localName).
			Str("newParent", parentID).
			Str("newName", name).
			Str("id", id).
			Str("delta", "rename").
			Msg("Applying server-side rename")
		oldParentID := local.ParentID()
		// local rename only
		f.MovePath(oldParentID, parentID, localName, name, f.auth)
		// do not return, there may be additional changes
	}

	// Finally, check if the content/metadata of the remote has changed.
	// "Interesting" changes must be synced back to our local state without
	// data loss or corruption. Currently the only thing the local filesystem
	// actually modifies remotely is the actual file data, so we simply accept
	// the remote metadata changes that do not deal with the file's content
	// changing.
	if delta.ModTimeUnix() > local.ModTime() && !delta.ETagIsMatch(local.ETag) {
		sameContent := false
		if !delta.IsDir() && delta.File != nil {
			local.RLock()
			sameContent = local.VerifyChecksum(delta.File.Hashes.QuickXorHash)
			local.RUnlock()
		}

		if !sameContent {
			//TODO check if local has changes and rename the server copy if so
			ctx.Info().Str("delta", "overwrite").
				Msg("Overwriting local item, no local changes to preserve.")
			// update modtime, hashes, purge any local content in memory
			local.Lock()
			defer local.Unlock()
			local.DriveItem.ModTime = delta.ModTime
			local.DriveItem.Size = delta.Size
			local.DriveItem.ETag = delta.ETag
			// the rest of these are harmless when this is a directory
			// as they will be null anyways
			local.DriveItem.File = delta.File
			local.hasChanges = false
			return nil
		}
	}

	ctx.Trace().Str("delta", "skip").Msg("Skipping, no changes relative to local state.")
	return nil
}

// remoteTarget is an item in another drive whose state must be polled.
type remoteTarget struct {
	inodeID  string // the ID the item is cached under
	driveID  string
	targetID string
	isDir    bool
}

// remoteTargets returns all folders in the cache that live in other drives and
// whose children have already been fetched, as well as all links to files in
// other drives. The delta API of the user's drive does not report changes to
// either of these.
func (f *Filesystem) remoteTargets() []remoteTarget {
	targets := make([]remoteTarget, 0)
	f.metadata.Range(func(k interface{}, v interface{}) bool {
		inode := v.(*Inode)
		inode.RLock()
		fetched := inode.children != nil
		inode.RUnlock()
		driveID, targetID := inode.Target()
		isDir := inode.IsDir()
		isLink := inode.remoteTargetID() != ""
		if f.isForeignDrive(driveID) && ((isDir && fetched) || (!isDir && isLink)) {
			targets = append(targets, remoteTarget{
				inodeID:  inode.ID(),
				driveID:  driveID,
				targetID: targetID,
				isDir:    isDir,
			})
		}
		return true
	})
	return targets
}

// pollRemoteFolders re-fetches items in other drives (like folders linked from
// other SharePoint sites) and applies any changes as if they were deltas.
func (f *Filesystem) pollRemoteFolders(auth *graph.Auth) {
	for _, target := range f.remoteTargets() {
		ctx := log.With().
			Str("driveID", target.driveID).
			Str("id", target.targetID).
			Logger()
		if target.isDir {
			snapshot := f.childSnapshot(target.inodeID)
			fetched, err := graph.GetItemChildrenDrive(f.apiDrive(target.driveID), target.targetID, auth)
			if err != nil {
				ctx.Warn().Err(err).Msg("Could not poll remote folder for changes.")
			} else {
				f.applyRemoteListing(target.inodeID, snapshot, fetched)
			}
		} else {
			item, err := graph.GetItemDrive(f.apiDrive(target.driveID), target.targetID, auth)
			if err != nil {
				ctx.Warn().Err(err).Msg("Could not poll remote file for changes.")
			} else {
				f.applyRemoteFile(target.inodeID, item)
			}
		}
	}
}

// childSnapshot returns the set of child IDs a folder currently has cached.
func (f *Filesystem) childSnapshot(folderID string) map[string]bool {
	snapshot := make(map[string]bool)
	if folder := f.GetID(folderID); folder != nil {
		folder.RLock()
		for _, childID := range folder.children {
			snapshot[childID] = true
		}
		folder.RUnlock()
	}
	return snapshot
}

// applyRemoteFile applies the server state of a linked file in another drive
// to the link inode.
func (f *Filesystem) applyRemoteFile(linkID string, item *graph.DriveItem) {
	link := f.GetID(linkID)
	if link == nil {
		return
	}
	link.RLock()
	item.ID = link.DriveItem.ID
	item.Name = link.DriveItem.Name
	parent := link.DriveItem.Parent
	if parent != nil {
		copied := *parent
		item.Parent = &copied
	}
	link.RUnlock()
	if parent != nil {
		f.applyDelta(item)
	}
}

// applyRemoteListing applies a fresh listing of a remote folder's children to
// the cache. snapshot is the set of child IDs the folder had before the listing
// was fetched - only those are considered for deletion or moves, so that local
// changes made while the listing was being fetched are not reverted.
func (f *Filesystem) applyRemoteListing(folderID string, snapshot map[string]bool, fetched []*graph.DriveItem) {
	present := make(map[string]bool)
	for _, item := range fetched {
		if item.Parent == nil {
			item.Parent = &graph.DriveItemParent{}
		}
		item.Parent.ID = folderID
		present[item.ID] = true
		local := f.GetID(item.ID)
		movedLocally := snapshot[item.ID] && local != nil && local.ParentID() != folderID
		if !movedLocally {
			f.applyDelta(item)
		}
	}

	for childID := range snapshot {
		if !present[childID] && !isLocalID(childID) {
			child := f.GetID(childID)
			if child != nil && child.ParentID() == folderID && !child.HasChanges() {
				f.applyDelta(&graph.DriveItem{
					ID:      childID,
					Name:    child.Name(),
					Parent:  &graph.DriveItemParent{ID: folderID},
					Folder:  folderFacet(child.IsDir()),
					Deleted: &graph.Deleted{State: "deleted"},
				})
			}
		}
	}
}

func folderFacet(isDir bool) *graph.Folder {
	if isDir {
		return &graph.Folder{}
	}
	return nil
}
