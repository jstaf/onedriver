package fs

import (
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

// how often the list of shortcuts to items in other drives is refreshed. Their
// contents are refreshed every delta cycle by pollRemoteFolders.
const shortcutRefreshInterval = 5 * time.Minute

// loadShortcuts fetches the shortcuts to items in other drives and returns the
// previously known shortcuts.
func (f *Filesystem) loadShortcuts(auth *graph.Auth) (map[string]*graph.DriveItem, error) {
	items, err := graph.GetShortcuts(auth)
	if err != nil {
		return nil, err
	}
	shortcuts := make(map[string]*graph.DriveItem, len(items))
	for _, item := range items {
		shortcuts[item.ID] = item
	}
	f.shortcutsM.Lock()
	defer f.shortcutsM.Unlock()
	previous := f.shortcuts
	f.shortcuts = shortcuts
	f.shortcutsFetched = time.Now()
	return previous, nil
}

// withShortcuts adds the shortcuts located in a folder to a listing of the
// folder's children, as the API leaves them out.
func (f *Filesystem) withShortcuts(folderID string, children []*graph.DriveItem) []*graph.DriveItem {
	present := make(map[string]bool, len(children))
	for _, child := range children {
		present[child.ID] = true
	}
	f.shortcutsM.Lock()
	defer f.shortcutsM.Unlock()
	for id, shortcut := range f.shortcuts {
		local := f.GetID(id)
		movedLocally := local != nil && local.ParentID() != folderID
		if shortcut.Parent.ID == folderID && !present[id] && !movedLocally {
			children = append(children, copyShortcut(shortcut))
		}
	}
	return children
}

// pollShortcuts periodically refreshes the list of shortcuts and applies
// additions, renames, moves and removals of shortcuts to the cache, since the
// delta API does not report them.
func (f *Filesystem) pollShortcuts(auth *graph.Auth) {
	f.shortcutsM.Lock()
	due := f.shortcuts != nil && time.Since(f.shortcutsFetched) >= shortcutRefreshInterval
	f.shortcutsM.Unlock()
	if !due {
		return
	}
	previous, err := f.loadShortcuts(auth)
	if err != nil {
		log.Warn().Err(err).Msg("Could not refresh shortcuts to items in other drives.")
		return
	}
	f.applyShortcuts(previous)
}

// applyShortcuts applies the difference between the previously known and the
// current shortcuts to the cache.
func (f *Filesystem) applyShortcuts(previous map[string]*graph.DriveItem) {
	f.shortcutsM.Lock()
	current := make([]*graph.DriveItem, 0, len(f.shortcuts))
	for _, shortcut := range f.shortcuts {
		current = append(current, copyShortcut(shortcut))
	}
	removed := make([]string, 0)
	for id := range previous {
		if _, exists := f.shortcuts[id]; !exists {
			removed = append(removed, id)
		}
	}
	f.shortcutsM.Unlock()

	for _, shortcut := range current {
		// only folders whose children were already fetched need updating, the
		// rest will pick up the shortcut when they are listed
		if parent := f.GetID(shortcut.Parent.ID); parent != nil {
			parent.RLock()
			listed := parent.children != nil
			parent.RUnlock()
			if listed {
				f.applyDelta(shortcut)
			}
		}
	}

	for _, id := range removed {
		if local := f.GetID(id); local != nil && local.remoteTargetID() != "" &&
			!local.HasChanges() {
			log.Info().Str("id", id).Str("name", local.Name()).
				Msg("Shortcut was removed on the server, removing it locally.")
			f.DeleteID(id)
		}
	}
}

// copyShortcut copies a shortcut so the cache can modify it without affecting
// the list of known shortcuts.
func copyShortcut(shortcut *graph.DriveItem) *graph.DriveItem {
	copied := *shortcut
	parent := *shortcut.Parent
	copied.Parent = &parent
	return &copied
}
