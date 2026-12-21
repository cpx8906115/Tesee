package drives

// Write-path request bodies; see requests.go for the contract.

type guangyaCreateDirRequest struct {
	ParentID        string `json:"parentId"`
	DirName         string `json:"dirName"`
	FailIfNameExist bool   `json:"failIfNameExist"`
}

type guangyaTaskIDRequest struct {
	TaskID string `json:"taskId"`
}

type guangyaMoveRequest struct {
	FileIDs  []string `json:"fileIds"`
	ParentID string   `json:"parentId"`
}

type guangyaRenameRequest struct {
	FileID  string `json:"fileId"`
	NewName string `json:"newName"`
}

type guangyaFileIDsRequest struct {
	FileIDs []string `json:"fileIds"`
}

type guangyaShareIDRequest struct {
	ShareID string `json:"shareId"`
}

type guangyaShareTokenRequest struct {
	ShareID string `json:"shareId"`
	Code    string `json:"code"`
}

type guangyaShareListRequest struct {
	AccessToken string `json:"accessToken"`
	ParentID    string `json:"parentId"`
	Page        int    `json:"page"`
	PageSize    int    `json:"pageSize"`
	OrderBy     int    `json:"orderBy"`
	SortType    int    `json:"sortType"`
}

type guangyaRestoreShareRequest struct {
	AccessToken string   `json:"accessToken"`
	FileIDs     []string `json:"fileIds"`
	ParentID    string   `json:"parentId"`
}

type guangyaResolveRequest struct {
	URL string `json:"url"`
}

type guangyaCreateTaskRequest struct {
	URL      string `json:"url"`
	ParentID string `json:"parentId"`
	NewName  string `json:"newName,omitempty"`
}

type guangyaEmptyRequest struct{}



