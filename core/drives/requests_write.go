//go:build !drives_readonly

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

type p123UploadRequest struct {
	DriveID      int    `json:"driveId"`
	Etag         string `json:"etag"`
	FileName     string `json:"fileName"`
	ParentFileID int64  `json:"parentFileId"`
	Size         int64  `json:"size"`
	Type         int    `json:"type"`
	Duplicate    int    `json:"duplicate"`
}

type p123CopyFile struct {
	DriveID      int    `json:"drive_id"`
	FileID       int64  `json:"file_id"`
	FileName     string `json:"file_name"`
	Etag         string `json:"etag"`
	ParentFileID int64  `json:"parent_file_id"`
}

type p123CopyRequest struct {
	ShareKey     string         `json:"share_key"`
	CurrentLevel int            `json:"current_level"`
	Event        string         `json:"event"`
	FileList     []p123CopyFile `json:"file_list"`
	SharePwd     string         `json:"share_pwd,omitempty"`
}
