package graph

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetItem(t *testing.T) {
	t.Parallel()
	var auth Auth
	auth.FromFile(".auth_tokens.json")
	item, err := GetItemPath("/", &auth)
	assert.NoError(t, err)
	assert.Equal(t, "root", item.Name, "Failed to fetch directory root.")

	_, err = GetItemPath("/lkjfsdlfjdwjkfl", &auth)
	assert.Error(t, err, "We didn't return an error for a non-existent item!")
}

// Links to items in other drives (like folders added from other SharePoint
// sites) only carry the folder/file facets on the remoteItem.
func TestRemoteItem(t *testing.T) {
	t.Parallel()
	var folder DriveItem
	assert.NoError(t, json.Unmarshal([]byte(`{
		"id": "local-link-id",
		"name": "Shared Docs",
		"parentReference": {"id": "root-id", "driveId": "me"},
		"remoteItem": {
			"id": "remote-id",
			"folder": {"childCount": 3},
			"parentReference": {"driveId": "b!site", "driveType": "documentLibrary"}
		}
	}`), &folder))
	assert.True(t, folder.IsRemote())
	assert.True(t, folder.IsDir())

	var file DriveItem
	assert.NoError(t, json.Unmarshal([]byte(`{
		"id": "local-link-id",
		"name": "report.docx",
		"remoteItem": {
			"id": "remote-id",
			"size": 42,
			"file": {"hashes": {"quickXorHash": "abc"}},
			"parentReference": {"driveId": "b!site"}
		}
	}`), &file))
	assert.True(t, file.IsRemote())
	assert.False(t, file.IsDir())
	file.FillFromRemote()
	assert.Equal(t, uint64(42), file.Size)
	assert.True(t, file.VerifyChecksum("abc"))

	var local DriveItem
	assert.NoError(t, json.Unmarshal([]byte(`{"id": "x", "file": {}}`), &local))
	assert.False(t, local.IsRemote())
}
