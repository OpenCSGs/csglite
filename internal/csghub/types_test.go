package csghub

import (
	"encoding/json"
	"testing"
)

func TestModelDeserialization(t *testing.T) {
	raw := `{
		"id": 367,
		"name": "csg-wukong-1B",
		"nickname": "csg-wukong-1B",
		"description": "test model",
		"likes": 12,
		"downloads": 16846,
		"path": "OpenCSG/csg-wukong-1B",
		"repository_id": 818,
		"private": false,
		"license": "apache-2.0",
		"default_branch": "main",
		"tags": [{"name": "safetensors", "category": "framework", "built_in": true}],
		"repository": {
			"http_clone_url": "https://opencsg.com/models/OpenCSG/csg-wukong-1B.git",
			"ssh_clone_url": "git@hub.opencsg.com:models/OpenCSG/csg-wukong-1B.git"
		},
		"metadata": {
			"model_params": 1.1,
			"tensor_type": "F16",
			"architecture": "LlamaForCausalLM"
		}
	}`

	var m Model
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}

	if m.ID != 367 {
		t.Errorf("ID = %d, want 367", m.ID)
	}
	if m.Name != "csg-wukong-1B" {
		t.Errorf("Name = %q, want %q", m.Name, "csg-wukong-1B")
	}
	if m.Path != "OpenCSG/csg-wukong-1B" {
		t.Errorf("Path = %q, want %q", m.Path, "OpenCSG/csg-wukong-1B")
	}
	if m.Downloads != 16846 {
		t.Errorf("Downloads = %d, want 16846", m.Downloads)
	}
	if m.License != "apache-2.0" {
		t.Errorf("License = %q, want %q", m.License, "apache-2.0")
	}
	if m.DefaultBranch != "main" {
		t.Errorf("DefaultBranch = %q, want %q", m.DefaultBranch, "main")
	}
	if len(m.Tags) != 1 {
		t.Fatalf("Tags len = %d, want 1", len(m.Tags))
	}
	if m.Tags[0].Name != "safetensors" {
		t.Errorf("Tags[0].Name = %q, want %q", m.Tags[0].Name, "safetensors")
	}
	if m.Metadata.Architecture != "LlamaForCausalLM" {
		t.Errorf("Metadata.Architecture = %q, want %q", m.Metadata.Architecture, "LlamaForCausalLM")
	}
}

func TestUserPersonalNamespaceUUID(t *testing.T) {
	for _, tc := range []struct {
		name string
		user *User
		want string
	}{
		{
			name: "personal namespace differs from user uuid",
			user: &User{
				Username:   "alice",
				UUID:       "user-1",
				Namespaces: []Namespace{{Path: "alice", Type: "user", UUID: "personal-ns-1"}},
			},
			want: "personal-ns-1",
		},
		{
			name: "personal namespace matches user uuid",
			user: &User{
				Username:   "alice",
				UUID:       "user-1",
				Namespaces: []Namespace{{Path: "alice", Type: "user", UUID: "user-1"}},
			},
			want: "user-1",
		},
		{
			name: "namespace path case differs from username",
			user: &User{
				Username:   "AIAllies",
				UUID:       "user-1",
				Namespaces: []Namespace{{Path: "aiallies", Type: "user", UUID: "personal-ns-1"}},
			},
			want: "personal-ns-1",
		},
		{
			name: "single personal namespace with drifted path",
			user: &User{
				Username:   "alice",
				UUID:       "user-1",
				Namespaces: []Namespace{{Path: "alice-old", Type: "user", UUID: "personal-ns-1"}},
			},
			want: "personal-ns-1",
		},
		{
			name: "multiple personal namespaces without path match",
			user: &User{
				Username: "alice",
				UUID:     "user-1",
				Namespaces: []Namespace{
					{Path: "alice-old", Type: "user", UUID: "personal-ns-1"},
					{Path: "alice-archive", Type: "user", UUID: "personal-ns-2"},
				},
			},
			want: "user-1",
		},
		{
			name: "personal namespace UUID is empty",
			user: &User{
				Username:   "alice",
				UUID:       "user-1",
				Namespaces: []Namespace{{Path: "alice", Type: "user", UUID: " "}},
			},
			want: "user-1",
		},
		{
			name: "organization namespace is not the billing identity",
			user: &User{
				Username:   "alice",
				UUID:       "user-1",
				Namespaces: []Namespace{{Path: "team", Type: "org", UUID: "org-ns-1"}},
			},
			want: "user-1",
		},
		{
			name: "older server omits namespaces",
			user: &User{Username: "alice", UUID: "user-1"},
			want: "user-1",
		},
		{
			name: "nil user",
			user: nil,
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.user.PersonalNamespaceUUID(); got != tc.want {
				t.Fatalf("PersonalNamespaceUUID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUserNamespacesDeserialization(t *testing.T) {
	raw := `{"username":"alice","uuid":"user-1","namespaces":[{"Path":"alice","Type":"user","UUID":"personal-ns-1"},{"Path":"team","Type":"org","UUID":"org-ns-1"}]}`
	var user User
	if err := json.Unmarshal([]byte(raw), &user); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if len(user.Namespaces) != 2 {
		t.Fatalf("Namespaces len = %d, want 2", len(user.Namespaces))
	}
	if user.Namespaces[0].Path != "alice" || user.Namespaces[0].Type != "user" || user.Namespaces[0].UUID != "personal-ns-1" {
		t.Fatalf("unexpected personal namespace: %+v", user.Namespaces[0])
	}
	if got := user.PersonalNamespaceUUID(); got != "personal-ns-1" {
		t.Fatalf("PersonalNamespaceUUID() = %q, want personal-ns-1", got)
	}
}

func TestRepoFileDeserialization(t *testing.T) {
	raw := `{
		"name": "model.safetensors",
		"type": "file",
		"size": 2200119664,
		"path": "model.safetensors",
		"sha": "c796d9a6d0677968fbe2df54fe1411ae44268b43",
		"lfs": true,
		"lfs_sha256": "c937f6bbe8b1461b1b402195d6b906b1c88ac6b852ef656569314136beab4748",
		"lfs_pointer_size": 135,
		"lfs_relative_path": "c9/37/f6bbe8b1461b1b402195d6b906b1c88ac6b852ef656569314136beab4748"
	}`

	var f RepoFile
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}

	if f.Name != "model.safetensors" {
		t.Errorf("Name = %q, want %q", f.Name, "model.safetensors")
	}
	if !f.LFS {
		t.Error("LFS = false, want true")
	}
	if f.Size != 2200119664 {
		t.Errorf("Size = %d, want 2200119664", f.Size)
	}
	if f.LFSSHA256 != "c937f6bbe8b1461b1b402195d6b906b1c88ac6b852ef656569314136beab4748" {
		t.Errorf("LFSSHA256 = %q", f.LFSSHA256)
	}
}

func TestAPIResponseDeserialization(t *testing.T) {
	raw := `{"msg": "OK", "data": {"id": 1, "name": "test"}}`
	var resp APIResponse[Model]
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if resp.Msg != "OK" {
		t.Errorf("Msg = %q, want %q", resp.Msg, "OK")
	}
	if resp.Data.Name != "test" {
		t.Errorf("Data.Name = %q, want %q", resp.Data.Name, "test")
	}
}

func TestListResponseDeserialization(t *testing.T) {
	raw := `{"msg": "OK", "data": [{"id": 1, "name": "a"}, {"id": 2, "name": "b"}], "total": 100}`
	var resp ListResponse[Model]
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if resp.Total != 100 {
		t.Errorf("Total = %d, want 100", resp.Total)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("Data len = %d, want 2", len(resp.Data))
	}
}

func TestValidModelParams(t *testing.T) {
	valid := true
	invalid := false
	tests := []struct {
		name string
		meta ModelMetadata
		want float64
	}{
		{name: "missing flag keeps older payloads working", meta: ModelMetadata{ModelParams: 7}, want: 7},
		{name: "valid flag", meta: ModelMetadata{ModelParams: 7, ModelParamsValid: &valid}, want: 7},
		{name: "invalid flag", meta: ModelMetadata{ModelParams: 7, ModelParamsValid: &invalid}, want: 0},
		{name: "missing params", meta: ModelMetadata{ModelParamsValid: &valid}, want: 0},
		{name: "negative params", meta: ModelMetadata{ModelParams: -1, ModelParamsValid: &valid}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.meta.ValidModelParams(); got != tt.want {
				t.Fatalf("ValidModelParams() = %v, want %v", got, tt.want)
			}
		})
	}
}
