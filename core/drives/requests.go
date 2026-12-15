package drives

// Typed request bodies for Guangya/123 (stage-3 B). Field names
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

type p123DownloadInfoRequest struct {
	DriveID   int    `json:"driveId"`
	Etag      string `json:"etag"`
	FileID    int64  `json:"fileId"`
	S3KeyFlag string `json:"s3keyFlag"`
	Type      int    `json:"type"`
	FileName  string `json:"fileName"`
	Size      int64  `json:"size"`
}
