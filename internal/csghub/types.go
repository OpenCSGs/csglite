package csghub

import (
	"strings"
	"time"
)

// APIResponse wraps all CSGHub API responses.
type APIResponse[T any] struct {
	Msg  string `json:"msg"`
	Data T      `json:"data"`
}

// ListResponse wraps paginated list endpoints.
type ListResponse[T any] struct {
	Msg   string `json:"msg"`
	Data  []T    `json:"data"`
	Total int    `json:"total"`
}

// TokenDetail describes an access token and its owner.
type TokenDetail struct {
	Token       string    `json:"token"`
	TokenName   string    `json:"token_name"`
	Application string    `json:"application"`
	UserName    string    `json:"user_name"`
	UserUUID    string    `json:"user_uuid"`
	ExpireAt    time.Time `json:"expire_at"`
}

// Namespace identifies a personal or organization namespace returned with a
// user. The server serializes the fields without json tags, so the keys are
// capitalized.
type Namespace struct {
	Path string `json:"Path"`
	Type string `json:"Type"`
	UUID string `json:"UUID"`
}

// User represents a user returned by the CSGHub API.
type User struct {
	ID         int         `json:"id"`
	Username   string      `json:"username"`
	Nickname   string      `json:"nickname"`
	Email      string      `json:"email"`
	UUID       string      `json:"uuid"`
	Avatar     string      `json:"avatar"`
	Roles      []string    `json:"roles"`
	Phone      string      `json:"phone"`
	PhoneArea  string      `json:"phone_area"`
	Namespaces []Namespace `json:"namespaces"`
}

// PersonalNamespaceUUID returns the UUID of the user's personal namespace.
// Personal namespace UUIDs can differ from the user UUID, while the billing and
// built-in API key APIs identify accounts by namespace UUID. The namespace path
// normally equals the username, but a single personal namespace is accepted even
// when the path drifted. Older servers omit namespaces, in which case the user
// UUID remains the fallback.
func (u *User) PersonalNamespaceUUID() string {
	if u == nil {
		return ""
	}
	username := strings.TrimSpace(u.Username)
	var candidate string
	candidates := 0
	for _, ns := range u.Namespaces {
		if ns.Type != "user" {
			continue
		}
		uuid := strings.TrimSpace(ns.UUID)
		if uuid == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(ns.Path), username) {
			return uuid
		}
		candidate = uuid
		candidates++
	}
	if candidates == 1 {
		return candidate
	}
	return strings.TrimSpace(u.UUID)
}

// Model represents a model returned by the CSGHub API.
type Model struct {
	ID             int                    `json:"id"`
	Name           string                 `json:"name"`
	Nickname       string                 `json:"nickname"`
	Description    string                 `json:"description"`
	Likes          int                    `json:"likes"`
	Downloads      int                    `json:"downloads"`
	Path           string                 `json:"path"`
	RepositoryID   int                    `json:"repository_id"`
	Private        bool                   `json:"private"`
	Tags           []Tag                  `json:"tags"`
	Repository     Repository             `json:"repository"`
	DefaultBranch  string                 `json:"default_branch"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"updated_at"`
	License        string                 `json:"license"`
	Source         string                 `json:"source"`
	SyncStatus     string                 `json:"sync_status"`
	Metadata       ModelMetadata          `json:"metadata"`
	HFPath         string                 `json:"hf_path"`
	RepoSize       int64                  `json:"repo_size"`
	ArtifactSource string                 `json:"artifact_source,omitempty"`
	Revision       string                 `json:"revision,omitempty"`
	Provider       *ModelProviderMetadata `json:"provider,omitempty"`
}

// ModelProviderMetadata preserves source-native display fields without forcing
// Hugging Face or ModelScope payloads into the OpenCSG model shape.
type ModelProviderMetadata struct {
	HuggingFace *HuggingFaceModelMetadata `json:"huggingface,omitempty"`
	ModelScope  *ModelScopeModelMetadata  `json:"modelscope,omitempty"`
}

type HuggingFaceModelMetadata struct {
	Author       string   `json:"author,omitempty"`
	PipelineTag  string   `json:"pipeline_tag,omitempty"`
	LibraryName  string   `json:"library_name,omitempty"`
	Languages    []string `json:"languages,omitempty"`
	BaseModels   []string `json:"base_models,omitempty"`
	OriginalTags []string `json:"original_tags,omitempty"`
	Gated        bool     `json:"gated,omitempty"`
	SHA          string   `json:"sha,omitempty"`
}

type ModelScopeModelMetadata struct {
	DisplayName  string   `json:"display_name,omitempty"`
	Tasks        []string `json:"tasks,omitempty"`
	Libraries    []string `json:"libraries,omitempty"`
	ModelType    string   `json:"model_type,omitempty"`
	OriginalTags []string `json:"original_tags,omitempty"`
	Gated        bool     `json:"gated,omitempty"`
}

type Tag struct {
	Name     string `json:"name"`
	Category string `json:"category"`
	Group    string `json:"group"`
	BuiltIn  bool   `json:"built_in"`
	ShowName string `json:"show_name"`
}

type Repository struct {
	HTTPCloneURL string `json:"http_clone_url"`
	SSHCloneURL  string `json:"ssh_clone_url"`
}

type RepoExtraItem struct {
	RepoID         int   `json:"repo_id"`
	Size           int64 `json:"size"`
	LastCommitSize int64 `json:"last_commit_size"`
}

type ModelMetadata struct {
	ModelParams       float64 `json:"model_params"`
	ModelParamsValid  *bool   `json:"model_params_valid,omitempty"`
	TensorType        string  `json:"tensor_type"`
	Architecture      string  `json:"architecture"`
	MiniGPUMemoryGB   float64 `json:"mini_gpu_memory_gb"`
	MiniGPUFinetuneGB float64 `json:"mini_gpu_finetune_gb"`
	ModelType         string  `json:"model_type"`
	ClassName         string  `json:"class_name"`
}

// ValidModelParams returns the parameter count only when the scan that produced
// it is trusted. The hub flags estimates it cannot vouch for; using those (MoE
// repositories report total parameters) would hide models this machine can run.
// A missing flag keeps older payloads working.
func (m ModelMetadata) ValidModelParams() float64 {
	if m.ModelParams <= 0 {
		return 0
	}
	if m.ModelParamsValid != nil && !*m.ModelParamsValid {
		return 0
	}
	return m.ModelParams
}

// RepoFile represents a file in a model repository.
type RepoFile struct {
	Name            string     `json:"name"`
	Type            string     `json:"type"` // "file" or "dir"
	Size            int64      `json:"size"`
	Path            string     `json:"path"`
	Mode            string     `json:"mode"`
	SHA             string     `json:"sha"`
	LFS             bool       `json:"lfs"`
	LFSSHA256       string     `json:"lfs_sha256"`
	LFSPointerSize  int64      `json:"lfs_pointer_size"`
	LFSRelativePath string     `json:"lfs_relative_path"`
	LastCommitSHA   string     `json:"last_commit_sha"`
	Commit          FileCommit `json:"commit"`
}

type FileCommit struct {
	ID             string    `json:"id"`
	CommitterName  string    `json:"committer_name"`
	CommitterEmail string    `json:"committer_email"`
	CommitterDate  time.Time `json:"committer_date"`
	Message        string    `json:"message"`
}

// ModelListParams holds parameters for listing models.
type ModelListParams struct {
	Search      string
	Sort        string
	Page        int
	PerPage     int
	Source      string
	Framework   string
	TagCategory string
	TagName     string
	// Tags adds further tag filters after TagCategory/TagName. CSGHub accepts
	// repeated tag_category/tag_name pairs and returns only models carrying
	// every listed tag, so a task and a framework can be filtered together.
	Tags           []TagFilter
	ModelParamsMin string
	ModelParamsMax string
}

// TagFilter is one tag_category/tag_name pair of a model list query.
type TagFilter struct {
	Category string
	Name     string
}

// Dataset represents a dataset returned by the CSGHub API.
type Dataset struct {
	ID             int                      `json:"id"`
	Name           string                   `json:"name"`
	Nickname       string                   `json:"nickname"`
	Description    string                   `json:"description"`
	Likes          int                      `json:"likes"`
	Downloads      int                      `json:"downloads"`
	Path           string                   `json:"path"`
	RepositoryID   int                      `json:"repository_id"`
	Private        bool                     `json:"private"`
	Tags           []Tag                    `json:"tags"`
	Repository     Repository               `json:"repository"`
	DefaultBranch  string                   `json:"default_branch"`
	CreatedAt      time.Time                `json:"created_at"`
	UpdatedAt      time.Time                `json:"updated_at"`
	License        string                   `json:"license"`
	Source         string                   `json:"source"`
	SyncStatus     string                   `json:"sync_status"`
	HFPath         string                   `json:"hf_path"`
	ArtifactSource string                   `json:"artifact_source,omitempty"`
	Revision       string                   `json:"revision,omitempty"`
	RepoSize       int64                    `json:"repo_size,omitempty"`
	FileCount      int                      `json:"file_count,omitempty"`
	Provider       *DatasetProviderMetadata `json:"provider,omitempty"`
}

type DatasetProviderMetadata struct {
	HuggingFace *HuggingFaceDatasetMetadata `json:"huggingface,omitempty"`
	ModelScope  *ModelScopeDatasetMetadata  `json:"modelscope,omitempty"`
}

type HuggingFaceDatasetMetadata struct {
	Author         string   `json:"author,omitempty"`
	Languages      []string `json:"languages,omitempty"`
	TaskCategories []string `json:"task_categories,omitempty"`
	PrettyName     string   `json:"pretty_name,omitempty"`
	OriginalTags   []string `json:"original_tags,omitempty"`
	Gated          bool     `json:"gated,omitempty"`
	SHA            string   `json:"sha,omitempty"`
}

type ModelScopeDatasetMetadata struct {
	DisplayName  string   `json:"display_name,omitempty"`
	Languages    []string `json:"languages,omitempty"`
	Tasks        []string `json:"tasks,omitempty"`
	OriginalTags []string `json:"original_tags,omitempty"`
	Gated        bool     `json:"gated,omitempty"`
}

// DatasetListParams holds parameters for listing datasets.
type DatasetListParams struct {
	Search  string
	Sort    string
	Page    int
	PerPage int
	Source  string
}

// RepoSibling represents a file entry from the /csg/api/ endpoint.
type RepoSibling struct {
	RFilename string `json:"rfilename"`
}

// RepoInfoResponse is the response from the /csg/api/ repo info endpoint.
type RepoInfoResponse struct {
	SHA      string        `json:"sha"`
	ID       string        `json:"id"`
	Private  bool          `json:"private"`
	Siblings []RepoSibling `json:"siblings"`
}
