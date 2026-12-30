// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/model"
)

type modelProgressCallback func(detail string, completedBytes, totalBytes, speedBytesPerSec int64)

// partMeta records verified partial-file progress so Range resume detects
// corruption without re-reading multi-100 GB files on the sender.
type partMeta struct {
	Offset     int64  `json:"offset"`
	TotalSize  int64  `json:"total_size"`
	PartSHA256 string `json:"part_sha256,omitempty"`
}

// prepareDistributedModel resolves or downloads the model weights for one
// distributed deployment assignment, returning the host directory to bind-mount
// read-only at /models.
func (m *Manager) prepareDistributedModel(
	ctx context.Context,
	a DistributedAssignment,
	authToken string,
	ephemeralToken string,
	onProgress modelProgressCallback,
) (string, error) {
	host, ok := m.opts.Host.(DistributedDeploymentHost)
	if !ok {
		return "", errors.New("node host does not support distributed deployments")
	}
	ms := a.Spec.Model
	switch ms.SourceType {
	case "local_path":
		allowed := AllowedDockerModelRoots(host.ModelDir(), os.Getenv(EnvDockerModelDirs))
		realDir, err := ResolveWhitelistedModelDir(ms.LocalPath, allowed)
		if err != nil {
			return "", err
		}
		if onProgress != nil {
			onProgress("mounted whitelisted local directory", 0, 0, 0)
		}
		return realDir, nil

	case "peer":
		return m.prepareModelFromPeer(ctx, host, a, ephemeralToken, onProgress)

	case "registry":
		// Already present locally with matching revision?
		if dir, ok := m.localModelIfMatches(host, ms.Repository, ms.ArtifactSource, ms.Revision); ok {
			if onProgress != nil {
				onProgress("using cached local model", 0, 0, 0)
			}
			return dir, nil
		}
		// Try cluster high-speed peer copy first when peers already hold it.
		if len(a.Plan.ModelPeerNodeUUIDs) > 0 || a.Plan.EphemeralPeerURL != "" {
			if dir, err := m.prepareModelFromPeer(ctx, host, a, ephemeralToken, onProgress); err == nil {
				return dir, nil
			} else if ctx.Err() != nil {
				return "", ctx.Err()
			} else {
				m.logf("cluster: peer model copy unavailable for %s (%v); falling back to registry %s", ms.Repository, err, ms.ArtifactSource)
			}
		}
		overrideBaseURL := strings.TrimSpace(a.Plan.ResolvedModelBaseURL)
		if overrideBaseURL != "" && m.logf != nil {
			m.logf("cluster: preparing registry model %s (%s) via controller endpoint %s", ms.Repository, ms.ArtifactSource, overrideBaseURL)
		}
		return host.PrepareRegistryModel(ctx, ms.Repository, ms.ArtifactSource, ms.Revision, overrideBaseURL, authToken, func(completed, total, speed int64, detail string) {
			if onProgress != nil {
				onProgress(detail, completed, total, speed)
			}
		})

	case "custom_url":
		if ms.ArchiveURL != "" {
			return m.prepareModelFromHTTPArchiveOrManifest(ctx, host, ms, authToken, onProgress)
		}
		// Custom Mirror Base URL (HF / ModelScope / CSGHub mirror)
		if dir, ok := m.localModelIfMatches(host, ms.Repository, ms.ArtifactSource, ms.Revision); ok {
			if onProgress != nil {
				onProgress("using cached local model", 0, 0, 0)
			}
			return dir, nil
		}
		if len(a.Plan.ModelPeerNodeUUIDs) > 0 || a.Plan.EphemeralPeerURL != "" {
			if dir, err := m.prepareModelFromPeer(ctx, host, a, ephemeralToken, onProgress); err == nil {
				return dir, nil
			} else if ctx.Err() != nil {
				return "", ctx.Err()
			}
		}
		return host.PrepareRegistryModel(ctx, ms.Repository, ms.ArtifactSource, ms.Revision, ms.CustomBaseURL, authToken, func(completed, total, speed int64, detail string) {
			if onProgress != nil {
				onProgress(detail, completed, total, speed)
			}
		})

	default:
		return "", fmt.Errorf("unsupported model source_type %q", ms.SourceType)
	}
}

func (m *Manager) localModelIfMatches(host DistributedDeploymentHost, repo, artifactSource, wantRev string) (string, bool) {
	dir, ok := host.ResolveLocalModelDir(repo, artifactSource)
	if !ok {
		return "", false
	}
	if wantRev != "" && !manifestMatchesRevision(filepath.Join(dir, "manifest.json"), wantRev) {
		return "", false
	}
	return dir, true
}

func manifestMatchesRevision(manifestPath, wantRev string) bool {
	wantRev = strings.TrimSpace(wantRev)
	if wantRev == "" {
		return true
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return false
	}
	return manifestJSONMatchesRevision(raw, wantRev)
}

func manifestJSONMatchesRevision(raw []byte, wantRev string) bool {
	wantRev = strings.TrimSpace(wantRev)
	if wantRev == "" {
		return true
	}
	var mf struct {
		Revision          string `json:"revision"`
		RequestedRevision string `json:"requested_revision"`
		ResolvedRevision  string `json:"resolved_revision"`
	}
	if json.Unmarshal(raw, &mf) != nil {
		return false
	}
	return strings.TrimSpace(mf.Revision) == wantRev ||
		strings.TrimSpace(mf.RequestedRevision) == wantRev ||
		strings.TrimSpace(mf.ResolvedRevision) == wantRev
}

func modelClusterLookupID(repo, artifactSource string) string {
	src := strings.ToLower(strings.TrimSpace(artifactSource))
	if src == "" || src == "opencsg" {
		return strings.Trim(strings.TrimSpace(repo), "/")
	}
	return src + "/" + strings.Trim(strings.TrimSpace(repo), "/")
}

func (m *Manager) prepareModelFromPeer(
	ctx context.Context,
	host DistributedDeploymentHost,
	a DistributedAssignment,
	ephemeralToken string,
	onProgress modelProgressCallback,
) (string, error) {
	ms := a.Spec.Model
	if dir, ok := m.localModelIfMatches(host, ms.Repository, ms.ArtifactSource, ms.Revision); ok {
		return dir, nil
	}
	if a.Plan.EphemeralPeerURL != "" && a.Plan.EphemeralPeerFingerprint != "" {
		return m.copyModelFromEphemeralPeer(ctx, host, a, ephemeralToken, onProgress)
	}
	if m.mode() != "" {
		return "", errors.New("peer model transfer in public mode requires direct LAN reachability between workers")
	}

	candidates := m.modelPeerCandidates(a)
	if len(candidates) == 0 {
		return "", errors.New("no online peer node available for model transfer")
	}
	modelID := modelClusterLookupID(ms.Repository, ms.ArtifactSource)
	destDir := m.modelDestDir(host.ModelDir(), ms)

	var lastErr error
	for _, peerUUID := range candidates {
		mem, ok := m.store.Member(peerUUID)
		if !ok {
			continue
		}
		for _, addr := range m.highSpeedPeerEndpoints(mem) {
			m.logf("cluster: syncing model %s from LAN peer=%s addr=%s", modelID, mem.Name, addr)
			if err := m.syncModelFromLANPeer(ctx, mem, addr, modelID, ms.Revision, destDir, onProgress); err != nil {
				m.logf("cluster: peer model sync failed peer=%s addr=%s model=%s: %v", mem.Name, addr, modelID, err)
				lastErr = err
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				continue
			}
			m.logf("cluster: synced model %s from LAN peer=%s addr=%s into %s", modelID, mem.Name, addr, destDir)
			return destDir, nil
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("peer model sync failed: %w", lastErr)
	}
	return "", errors.New("peer model sync failed: no reachable source peer")
}

func (m *Manager) modelPeerCandidates(a DistributedAssignment) []string {
	var out []string
	seen := map[string]bool{m.identity.UUID: true}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	add(a.Spec.Model.SourceNodeUUID)
	for _, id := range a.Plan.ModelPeerNodeUUIDs {
		add(id)
	}
	return out
}

func (m *Manager) modelDestDir(modelDir string, ms DistributedModelSpec) string {
	if ms.SourceType == "custom_url" && ms.ArchiveURL != "" {
		return filepath.Join(modelDir, "custom", shortHash(ms.ArchiveURL))
	}
	parts := strings.Split(strings.Trim(ms.Repository, "/"), "/")
	src := strings.ToLower(strings.TrimSpace(ms.ArtifactSource))
	if src == "" {
		src = "opencsg"
	}
	if len(parts) == 2 {
		// Always reuse canonical internal/model.RegistryModelDir so peer-copied
		// HuggingFace / ModelScope models land under .registries/<source>/...
		// and are immediately discoverable by ModelBundle and ResolveLocalModelDir.
		return model.RegistryModelDir(modelDir, src, parts[0], parts[1])
	}
	return filepath.Join(modelDir, "custom", shortHash(ms.Repository))
}

func (m *Manager) syncModelFromLANPeer(
	ctx context.Context,
	mem Member,
	addr string,
	modelID string,
	wantRevision string,
	destDir string,
	onProgress modelProgressCallback,
) error {
	var bundle ModelBundle
	bCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err := m.peerJSON(bCtx, mem, addr, http.MethodGet, peerPathModelBundle+"?model="+url.QueryEscape(modelID), nil, &bundle)
	cancel()
	if err != nil {
		return err
	}
	if len(bundle.Files) == 0 {
		return fmt.Errorf("peer %s returned an empty model bundle", mem.Name)
	}
	if err := checkBundlePaths(bundle); err != nil {
		return err
	}
	if wantRevision != "" && !manifestJSONMatchesRevision(bundle.Manifest, wantRevision) {
		return fmt.Errorf("peer %s model revision does not match requested revision %q", mem.Name, wantRevision)
	}

	client := m.peers.get(mem.UUID, mem.CertFingerprint)
	baseURL := "https://" + addr + peerPathModelFile
	return m.downloadBundleFiles(ctx, client, "", baseURL, modelID, mem.Name, bundle, destDir, onProgress)
}

func (m *Manager) copyModelFromEphemeralPeer(
	ctx context.Context,
	host DistributedDeploymentHost,
	a DistributedAssignment,
	token string,
	onProgress modelProgressCallback,
) (string, error) {
	ms := a.Spec.Model
	modelID := modelClusterLookupID(ms.Repository, ms.ArtifactSource)
	destDir := m.modelDestDir(host.ModelDir(), ms)
	client := ephemeralPinnedHTTPClient(a.Plan.EphemeralPeerFingerprint)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Plan.EphemeralPeerURL+"/bundle?model="+url.QueryEscape(modelID), nil)
	if err != nil {
		return "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ephemeral peer bundle answered HTTP %d", resp.StatusCode)
	}
	var bundle ModelBundle
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&bundle); err != nil {
		return "", err
	}
	if err := checkBundlePaths(bundle); err != nil {
		return "", err
	}
	if err := m.downloadBundleFiles(ctx, client, token, a.Plan.EphemeralPeerURL+"/file", modelID, "cluster-peer", bundle, destDir, onProgress); err != nil {
		return "", err
	}
	return destDir, nil
}

// downloadBundleFiles performs incremental file-level skipping, disk reserve
// prechecking, backward-compatible HTTP Range (206) resume with .part.meta
// verification, and 120s idle-progress timeout for >100 GB shards.
func (m *Manager) downloadBundleFiles(
	ctx context.Context,
	client *http.Client,
	bearerToken string,
	fileEndpoint string,
	modelID string,
	peerLabel string,
	bundle ModelBundle,
	destDir string,
	onProgress modelProgressCallback,
) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}

	var totalBytes, alreadyBytes int64
	for _, f := range bundle.Files {
		totalBytes += f.Size
		finalPath := filepath.Join(destDir, filepath.FromSlash(f.Path))
		if info, err := os.Stat(finalPath); err == nil && info.Size() == f.Size {
			alreadyBytes += f.Size
		}
	}
	remaining := totalBytes - alreadyBytes
	if remaining > 0 {
		if err := m.checkDiskSpaceForBytes(destDir, remaining); err != nil {
			return err
		}
	}

	doneBytes := alreadyBytes
	for _, f := range bundle.Files {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		finalPath := filepath.Join(destDir, filepath.FromSlash(f.Path))
		if info, err := os.Stat(finalPath); err == nil && info.Size() == f.Size {
			continue // incremental skip
		}
		if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
			return err
		}
		if err := downloadPeerFileResumable(ctx, client, bearerToken, fileEndpoint, modelID, f, finalPath, func(fileDone, speed int64) {
			if onProgress != nil {
				onProgress(fmt.Sprintf("syncing %s from %s", f.Path, peerLabel), doneBytes+fileDone, totalBytes, speed)
			}
		}); err != nil {
			return err
		}
		doneBytes += f.Size
		if onProgress != nil {
			onProgress(fmt.Sprintf("synced %s from %s", f.Path, peerLabel), doneBytes, totalBytes, 0)
		}
	}

	if len(bundle.Manifest) > 0 {
		if err := writeFileAtomic(filepath.Join(destDir, "manifest.json"), bundle.Manifest, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func downloadPeerFileResumable(
	ctx context.Context,
	client *http.Client,
	bearerToken string,
	fileEndpoint string,
	modelID string,
	f BundleFile,
	finalPath string,
	onProgress func(fileDone, speed int64),
) error {
	partPath := finalPath + ".part"
	metaPath := finalPath + ".part.meta"

	offset := int64(0)
	if info, err := os.Stat(partPath); err == nil && info.Size() > 0 && info.Size() < f.Size {
		if verifyPartMeta(partPath, metaPath, info.Size(), f.Size) {
			offset = info.Size()
		} else {
			_ = os.Remove(partPath)
			_ = os.Remove(metaPath)
		}
	}

	q := url.Values{"model": {modelID}, "path": {f.Path}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileEndpoint+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	resumed := false
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if offset == 0 || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", offset)) {
			return fmt.Errorf("unexpected Content-Range %q for %s", resp.Header.Get("Content-Range"), f.Path)
		}
		resumed = true
	case http.StatusOK:
		// Legacy peer ignored Range header; restart cleanly from 0.
		offset = 0
		resumed = false
	default:
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("peer answered HTTP %d for %s: %s", resp.StatusCode, f.Path, strings.TrimSpace(string(raw)))
	}

	flags := os.O_CREATE | os.O_WRONLY
	if resumed {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	out, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		return err
	}
	pr := newIdleProgressReader(resp.Body, 120*time.Second, func(streamDone, speed int64) {
		if onProgress != nil {
			onProgress(offset+streamDone, speed)
		}
	})
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), pr)
	_ = pr.Close()
	closeErr := out.Close()
	if copyErr != nil {
		savePartMeta(partPath, metaPath, offset+written, f.Size)
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}

	expectedStream := f.Size - offset
	if written != expectedStream {
		savePartMeta(partPath, metaPath, offset+written, f.Size)
		return fmt.Errorf("short read for %s: got %d, expected %d", f.Path, written, expectedStream)
	}
	gotSliceDigest := hex.EncodeToString(hasher.Sum(nil))
	if resumed {
		if wantRangeDigest := strings.TrimSpace(resp.Trailer.Get(RangeSHA256Trailer)); wantRangeDigest != "" && !strings.EqualFold(wantRangeDigest, gotSliceDigest) {
			_ = os.Remove(partPath)
			_ = os.Remove(metaPath)
			return fmt.Errorf("range digest mismatch for %s", f.Path)
		}
	} else {
		if wantDigest := strings.TrimSpace(resp.Trailer.Get(SHA256Trailer)); wantDigest != "" && !strings.EqualFold(wantDigest, gotSliceDigest) {
			_ = os.Remove(partPath)
			_ = os.Remove(metaPath)
			return fmt.Errorf("digest mismatch for %s", f.Path)
		}
	}

	// Verify expected full-file SHA-256 when provided by the bundle (both on
	// resumed 206 transfers and full 200 transfers).
	if strings.TrimSpace(f.SHA256) != "" {
		var fullDigest string
		if resumed {
			var err error
			fullDigest, err = sha256File(partPath)
			if err != nil {
				return err
			}
		} else {
			fullDigest = gotSliceDigest
		}
		if !strings.EqualFold(fullDigest, strings.TrimSpace(f.SHA256)) {
			_ = os.Remove(partPath)
			_ = os.Remove(metaPath)
			return fmt.Errorf("full-file SHA-256 mismatch for %s", f.Path)
		}
	}

	_ = os.Remove(metaPath)
	return os.Rename(partPath, finalPath)
}

func savePartMeta(partPath, metaPath string, offset, total int64) {
	if offset <= 0 {
		return
	}
	meta := partMeta{Offset: offset, TotalSize: total}
	// Hash prefix for smaller files (<= 256 MiB); for huge >100 GB shards keep
	// fast metadata check + per-slice Range trailer verification.
	if offset <= 256<<20 {
		if d, err := sha256File(partPath); err == nil {
			meta.PartSHA256 = d
		}
	}
	if raw, err := json.Marshal(meta); err == nil {
		_ = os.WriteFile(metaPath, raw, 0o600)
	}
}

func verifyPartMeta(partPath, metaPath string, actualSize, totalSize int64) bool {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var meta partMeta
	if json.Unmarshal(raw, &meta) != nil {
		return false
	}
	if meta.Offset != actualSize || meta.TotalSize != totalSize {
		return false
	}
	if meta.PartSHA256 != "" {
		got, err := sha256File(partPath)
		if err != nil || !strings.EqualFold(got, meta.PartSHA256) {
			return false
		}
	}
	return true
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// customModelManifest supports JSON file lists hosted on a LAN HTTP server:
// {"files": [{"path": "config.json", "url": "http://...", "size": 123, "sha256": "..."}]}
type customModelManifest struct {
	Files []struct {
		Path   string `json:"path"`
		URL    string `json:"url,omitempty"`
		Size   int64  `json:"size,omitempty"`
		SHA256 string `json:"sha256,omitempty"`
	} `json:"files"`
}

// prepareModelFromHTTPArchiveOrManifest downloads either a JSON file manifest
// or a .tar/.tar.gz/.tar.zst archive from a LAN/private HTTP(S) URL with strict
// Tar-Slip/symlink protection and disk reserve checks.
func (m *Manager) prepareModelFromHTTPArchiveOrManifest(
	ctx context.Context,
	host DistributedDeploymentHost,
	ms DistributedModelSpec,
	authToken string,
	onProgress modelProgressCallback,
) (string, error) {
	if err := ValidateHTTPURL(ms.ArchiveURL); err != nil {
		return "", err
	}
	destDir := m.modelDestDir(host.ModelDir(), ms)
	if _, err := os.Stat(filepath.Join(destDir, "manifest.json")); err == nil {
		if onProgress != nil {
			onProgress("using cached custom URL model", 0, 0, 0)
		}
		return destDir, nil
	}

	client := safeHTTPClient(120 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ms.ArchiveURL, nil)
	if err != nil {
		return "", err
	}
	applyHTTPAuth(req, nil, authToken)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch custom model URL: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch custom model URL: HTTP %d", resp.StatusCode)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") || strings.HasSuffix(strings.ToLower(ms.ArchiveURL), ".json") {
		var mf customModelManifest
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&mf); err != nil {
			return "", fmt.Errorf("parse custom model manifest: %w", err)
		}
		if len(mf.Files) == 0 {
			return "", errors.New("custom model manifest contains no files")
		}
		return m.downloadCustomManifestFiles(ctx, client, ms.ArchiveURL, authToken, mf, destDir, onProgress)
	}

	tmpDir := destDir + ".extracting"
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return "", err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	maxBytes := m.maxExtractableBytes(filepath.Dir(destDir))
	total := resp.ContentLength
	pr := newIdleProgressReader(resp.Body, 120*time.Second, func(done, speed int64) {
		if onProgress != nil {
			onProgress("downloading custom model archive", done, total, speed)
		}
	})
	defer func() { _ = pr.Close() }()

	stream, decompCleanup, err := wrapArchiveDecompressor(ctx, pr, ms.ArchiveURL, host.TempDir())
	if err != nil {
		cleanup()
		return "", err
	}
	defer decompCleanup()

	files, err := safeExtractTar(stream, tmpDir, maxBytes)
	if err != nil {
		cleanup()
		return "", err
	}
	if err := writeCustomModelManifest(tmpDir, ms.ArchiveURL, files); err != nil {
		cleanup()
		return "", err
	}
	_ = os.RemoveAll(destDir)
	if err := os.Rename(tmpDir, destDir); err != nil {
		cleanup()
		return "", err
	}
	return destDir, nil
}

func (m *Manager) downloadCustomManifestFiles(
	ctx context.Context,
	client *http.Client,
	manifestURL, authToken string,
	mf customModelManifest,
	destDir string,
	onProgress modelProgressCallback,
) (string, error) {
	baseURL, err := url.Parse(manifestURL)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	var totalBytes int64
	for _, f := range mf.Files {
		if !safeRelPath(f.Path) {
			return "", fmt.Errorf("unsafe path %q in custom model manifest", f.Path)
		}
		totalBytes += f.Size
	}
	if totalBytes > 0 {
		if err := m.checkDiskSpaceForBytes(destDir, totalBytes); err != nil {
			return "", err
		}
	}
	var doneBytes int64
	var fileNames []string
	for _, f := range mf.Files {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		targetURL := strings.TrimSpace(f.URL)
		if targetURL == "" {
			relURL, err := url.Parse(f.Path)
			if err != nil {
				return "", err
			}
			targetURL = baseURL.ResolveReference(relURL).String()
		}
		if err := ValidateHTTPURL(targetURL); err != nil {
			return "", err
		}
		finalPath := filepath.Join(destDir, filepath.FromSlash(f.Path))
		if info, err := os.Stat(finalPath); err == nil && f.Size > 0 && info.Size() == f.Size {
			doneBytes += f.Size
			fileNames = append(fileNames, f.Path)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return "", err
		}
		applyHTTPAuth(req, nil, authToken)
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return "", fmt.Errorf("download %s: HTTP %d", f.Path, resp.StatusCode)
		}
		partPath := finalPath + ".part"
		out, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			resp.Body.Close()
			return "", err
		}
		pr := newIdleProgressReader(resp.Body, 120*time.Second, func(streamDone, speed int64) {
			if onProgress != nil {
				onProgress("downloading "+f.Path, doneBytes+streamDone, totalBytes, speed)
			}
		})
		h := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(out, h), pr)
		_ = pr.Close()
		resp.Body.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if f.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), strings.TrimSpace(f.SHA256)) {
			_ = os.Remove(partPath)
			return "", fmt.Errorf("SHA-256 mismatch for %s", f.Path)
		}
		if err := os.Rename(partPath, finalPath); err != nil {
			return "", err
		}
		doneBytes += written
		fileNames = append(fileNames, f.Path)
	}
	if err := writeCustomModelManifest(destDir, manifestURL, fileNames); err != nil {
		return "", err
	}
	return destDir, nil
}

// safeExtractTar extracts a tar stream into destDir while strictly rejecting
// path traversal (.., absolute paths), symlinks/hardlinks, device files, and
// exceeding maxBytes (Tar-Slip & decompression bomb protection).
func safeExtractTar(r io.Reader, destDir string, maxBytes int64) ([]string, error) {
	tr := tar.NewReader(r)
	absDest, err := filepath.Abs(destDir)
	if err != nil {
		return nil, err
	}
	var extracted []string
	var totalWritten int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar archive: %w", err)
		}
		cleanRel := strings.TrimPrefix(path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/")), "./")
		if cleanRel == "." || cleanRel == "" {
			continue
		}
		if !safeRelPath(cleanRel) {
			return nil, fmt.Errorf("unsafe tar entry path %q", hdr.Name)
		}
		target := filepath.Join(absDest, filepath.FromSlash(cleanRel))
		rel, err := filepath.Rel(absDest, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("tar entry %q escapes destination", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			if hdr.Size < 0 {
				return nil, fmt.Errorf("invalid negative size for tar entry %q", hdr.Name)
			}
			if maxBytes > 0 && totalWritten+hdr.Size > maxBytes {
				return nil, errors.New("extracted model archive exceeds available disk space after reserve")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return nil, err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, hdr.Size))
			closeErr := out.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			totalWritten += n
			extracted = append(extracted, cleanRel)
		case tar.TypeSymlink, tar.TypeLink:
			return nil, fmt.Errorf("links are not allowed in model archives: %q", hdr.Name)
		default:
			return nil, fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}
	if len(extracted) == 0 {
		return nil, errors.New("model archive contained no files")
	}
	return extracted, nil
}

func writeCustomModelManifest(dir, sourceURL string, files []string) error {
	manifest := map[string]any{
		"namespace":       "custom",
		"name":            shortHash(sourceURL),
		"artifact_source": "custom_url",
		"source_url":      sourceURL,
		"files":           files,
		"downloaded_at":   time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, "manifest.json"), raw, 0o644)
}

func (m *Manager) checkDiskSpaceForBytes(dir string, needed int64) error {
	st := m.cachedLocalStatus(context.Background())
	if st == nil || st.Disk.Free == 0 {
		return nil
	}
	reserve := uint64(m.store.Settings().DiskReserveGB) * (1 << 30)
	if st.Disk.Free <= reserve || uint64(needed) > st.Disk.Free-reserve {
		return fmt.Errorf("insufficient disk space: need %.1f GiB, available %.1f GiB after %d GiB reserve",
			float64(needed)/(1<<30), float64(st.Disk.Free)/(1<<30), m.store.Settings().DiskReserveGB)
	}
	return nil
}

func (m *Manager) maxExtractableBytes(dir string) int64 {
	st := m.cachedLocalStatus(context.Background())
	if st == nil || st.Disk.Free == 0 {
		return 0
	}
	reserve := uint64(m.store.Settings().DiskReserveGB) * (1 << 30)
	if st.Disk.Free <= reserve {
		return 1 // fail immediately on first file
	}
	return int64(st.Disk.Free - reserve)
}

// parseByteRange parses an HTTP "Range: bytes=<start>-[<end>]" header.
func parseByteRange(header string, totalSize int64) (start, end int64, hasRange bool, err error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, 0, false, nil
	}
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, true, errors.New("unsupported range unit")
	}
	spec := strings.TrimPrefix(header, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, 0, true, errors.New("multiple ranges not supported")
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 || parts[0] == "" {
		return 0, 0, true, errors.New("invalid range syntax")
	}
	start, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= totalSize {
		return 0, 0, true, errors.New("range start out of bounds")
	}
	end = totalSize - 1
	if parts[1] != "" {
		parsedEnd, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || parsedEnd < start {
			return 0, 0, true, errors.New("invalid range end")
		}
		if parsedEnd < end {
			end = parsedEnd
		}
	}
	return start, end, true, nil
}
