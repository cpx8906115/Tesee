package drives

// Typed request bodies for Guangya (stage-3 B). Field names
// and presence match the previous map[string]any literals exactly
// (no omitempty where the map always sent the key; omitempty only
// where the map added the key conditionally). Responses stay
// jobj: upstream shapes vary by endpoint/version and the tolerant
// accessors in drives.go are the documented contract there.

type guangyaTokenRequest struct {
	ClientID     string `json:"client_id"`
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
}

type guangyaListRequest struct {
	ParentID string `json:"parentId"`
	Page     int    `json:"page"`
	PageSize int    `json:"pageSize"`
	OrderBy  int    `json:"orderBy"`
	SortType int    `json:"sortType"`
	ClientID string `json:"clientId"`
}

type guangyaFileIDRequest struct {
	FileID string `json:"fileId"`
}

