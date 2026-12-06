package graph

import (
	"bytes"
	"encoding/json"
)

// SharePointLibrary is a document library (drive) of a SharePoint site the user
// has access to.
type SharePointLibrary struct {
	DriveID string `json:"id"`
	Name    string `json:"name"` // usually "<site name> - <library name>"
	WebURL  string `json:"webUrl"`
}

type searchRequest struct {
	Requests []searchQuery `json:"requests"`
}

type searchQuery struct {
	EntityTypes []string `json:"entityTypes"`
	Query       struct {
		QueryString string `json:"queryString"`
	} `json:"query"`
	From int `json:"from"`
	Size int `json:"size"`
}

type searchResponse struct {
	Value []struct {
		HitsContainers []struct {
			Hits []struct {
				Resource SharePointLibrary `json:"resource"`
			} `json:"hits"`
			MoreResultsAvailable bool `json:"moreResultsAvailable"`
		} `json:"hitsContainers"`
	} `json:"value"`
}

// SearchLibraries finds all document libraries the user has access to. This
// uses the search API, since listing sites requires permissions onedriver does
// not have.
func SearchLibraries(auth *Auth) ([]SharePointLibrary, error) {
	libraries := make([]SharePointLibrary, 0)
	more := true
	for more {
		query := searchQuery{EntityTypes: []string{"drive"}, From: len(libraries), Size: 500}
		query.Query.QueryString = "*"
		body, _ := json.Marshal(searchRequest{Requests: []searchQuery{query}})
		resp, err := Post("/search/query", auth, bytes.NewReader(body))
		if err != nil {
			return libraries, err
		}
		var result searchResponse
		if err = json.Unmarshal(resp, &result); err != nil {
			return libraries, err
		}
		more = false
		for _, value := range result.Value {
			for _, container := range value.HitsContainers {
				for _, hit := range container.Hits {
					libraries = append(libraries, hit.Resource)
				}
				more = more || (container.MoreResultsAvailable && len(container.Hits) > 0)
			}
		}
	}
	return libraries, nil
}
