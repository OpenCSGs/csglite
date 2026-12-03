package model

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/opencsgs/csglite/internal/safefile"
)

type ImportSourceKind string

const (
	ImportSourceDirectory ImportSourceKind = "directory"
	ImportSourceArchive   ImportSourceKind = "archive"
	ImportSourceFile      ImportSourceKind = "file"
)

type ImportOptions struct {
	ModelID       string
	Source        string
	Kind          ImportSourceKind
	Overwrite     bool
	BeforeInstall func(modelID string) error
}

// Import copies a local source into the managed model store and writes a fresh manifest.
func (m *Manager) Import(opts ImportOptions) (*LocalModel, error) {
	return m.ImportContext(context.Background(), opts)
}

func (m *Manager) ImportContext(ctx context.Context, opts ImportOptions) (*LocalModel, error) {
	namespace, name, err := parseSafeLocalModelID(opts.ModelID)
	if err != nil {
		return nil, err
	}
	unlock, err := m.LockArtifact(ctx, namespace+"/"+name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if strings.TrimSpace(opts.Source) == "" {
		return nil, fmt.Errorf("source is required")
	}

	destDir := ModelDir(m.cfg.ModelDir, namespace, name)
	if err := m.checkImportIDUnique(namespace, name); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(destDir); err == nil && !opts.Overwrite {
		return nil, fmt.Errorf("model already exists")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	// Stage next to the destination so publishing the model by rename also
	// works when the configured model directory lives on a separate volume.
	stagingParent := filepath.Dir(destDir)
	if err := os.MkdirAll(stagingParent, 0o755); err != nil {
		return nil, fmt.Errorf("creating staging parent: %w", err)
	}
	staging, err := os.MkdirTemp(stagingParent, ".csghub-model-import-*")
	if err != nil {
		return nil, fmt.Errorf("creating staging dir: %w", err)
	}
	defer os.RemoveAll(staging)

	preparedDir := filepath.Join(staging, "files")
	if err := os.MkdirAll(preparedDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating prepared model directory: %w", err)
	}
	switch opts.Kind {
	case ImportSourceDirectory:
		stagingInfo, err := os.Stat(staging)
		if err != nil {
			return nil, err
		}
		if err := copyModelTreeContext(ctx, opts.Source, preparedDir, stagingInfo); err != nil {
			return nil, fmt.Errorf("copying model files: %w", err)
		}
	case ImportSourceFile:
		name := strings.TrimSpace(filepath.Base(opts.Source))
		if name == "" || name == "." || name == ".." {
			return nil, fmt.Errorf("invalid model filename %q", opts.Source)
		}
		if err := copyModelFile(ctx, opts.Source, filepath.Join(preparedDir, name), 0o644); err != nil {
			return nil, fmt.Errorf("copying model file: %w", err)
		}
	case ImportSourceArchive:
		if err := extractModelArchive(ctx, opts.Source, preparedDir); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported import source kind %q", opts.Kind)
	}

	preparedDir, err = modelContentRoot(preparedDir)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(filepath.Join(preparedDir, "manifest.json")); err != nil {
		return nil, fmt.Errorf("discarding source manifest: %w", err)
	}
	return m.installImportedDirectory(ctx, opts, namespace, name, preparedDir)
}

// ImportPreparedDirectory installs an already-staged directory into the managed
// model store without copying it through an additional prepared directory first.
func (m *Manager) ImportPreparedDirectory(opts ImportOptions) (*LocalModel, error) {
	namespace, name, err := parseSafeLocalModelID(opts.ModelID)
	if err != nil {
		return nil, err
	}
	unlock, err := m.LockArtifact(context.Background(), namespace+"/"+name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if strings.TrimSpace(opts.Source) == "" {
		return nil, fmt.Errorf("source is required")
	}
	if opts.Kind != ImportSourceDirectory {
		return nil, fmt.Errorf("unsupported import source kind %q", opts.Kind)
	}

	preparedDir, err := modelContentRoot(opts.Source)
	if err != nil {
		return nil, err
	}
	return m.installImportedDirectory(context.Background(), opts, namespace, name, preparedDir)
}

func (m *Manager) installImportedDirectory(ctx context.Context, opts ImportOptions, namespace, name, preparedDir string) (*LocalModel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, _, err := FindModelFile(preparedDir); err != nil {
		return nil, fmt.Errorf("no supported model weight file found")
	}

	card := modelCardMetadata(preparedDir)
	lm := &LocalModel{
		Namespace:    namespace,
		Name:         name,
		DownloadedAt: time.Now(),
		Origin:       LocalModelOriginUpload,
		PipelineTag:  DetectPipelineTag(preparedDir),
		Description:  stringMetadataValue(card["description"]),
		License:      stringMetadataValue(card["license"]),
	}
	if changed, err := ensureLocalModelFiles(ctx, preparedDir, lm); err != nil {
		return nil, fmt.Errorf("scanning model files: %w", err)
	} else if changed {
		lm.Format = DetectFormat(lm.Files)
		lm.Size = localModelEntriesSize(lm.FileEntries)
	}
	if lm.Format == FormatUnknown {
		return nil, fmt.Errorf("no supported model weight file found")
	}
	if err := SaveManifestInDir(preparedDir, lm); err != nil {
		return nil, fmt.Errorf("writing manifest: %w", err)
	}

	if err := m.checkImportIDUnique(namespace, name); err != nil {
		return nil, err
	}
	if opts.BeforeInstall != nil {
		if err := opts.BeforeInstall(namespace + "/" + name); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	destDir := ModelDir(m.cfg.ModelDir, namespace, name)
	if err := installPreparedModel(preparedDir, destDir, opts.Overwrite); err != nil {
		return nil, err
	}
	return LoadManifest(m.cfg.ModelDir, namespace, name)
}

// checkImportIDUnique rejects an import whose ID differs from an existing
// model's only by letter case. Case-insensitive filesystems (macOS, Windows)
// would merge the two into one directory while Linux keeps both, so the same
// IDs would name one model on some machines and two on others. An exact match
// is left to the overwrite check in installPreparedModel.
func (m *Manager) checkImportIDUnique(namespace, name string) error {
	models, err := m.List()
	if err != nil {
		return err
	}
	modelID := namespace + "/" + name
	for _, lm := range models {
		if lm == nil {
			continue
		}
		existing := lm.FullName()
		if existing != modelID && strings.EqualFold(existing, modelID) {
			return fmt.Errorf("model ID %q conflicts with existing model %q; IDs must differ by more than letter case", modelID, existing)
		}
	}
	return nil
}

func parseSafeLocalModelID(modelID string) (string, string, error) {
	namespace, name, err := csghub.ParseModelID(strings.TrimSpace(modelID))
	if err != nil {
		return "", "", err
	}
	if !safeModelIDSegment(namespace) || !safeModelIDSegment(name) {
		return "", "", fmt.Errorf("invalid model ID %q", modelID)
	}
	return namespace, name, nil
}

func safeModelIDSegment(segment string) bool {
	segment = strings.TrimSpace(segment)
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	if strings.ContainsAny(segment, `/\`) {
		return false
	}
	return filepath.Base(segment) == segment && path.Base(segment) == segment
}

func modelContentRoot(root string) (string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("reading model source: %w", err)
	}
	var meaningful []fs.DirEntry
	for _, entry := range entries {
		name := entry.Name()
		if name == "__MACOSX" || name == ".DS_Store" {
			continue
		}
		meaningful = append(meaningful, entry)
	}
	if len(meaningful) == 1 && meaningful[0].IsDir() {
		return filepath.Join(root, meaningful[0].Name()), nil
	}
	return root, nil
}

func copyModelTree(src, dst string) error {
	return copyModelTreeContext(context.Background(), src, dst, nil)
}

func copyModelTreeContext(ctx context.Context, src, dst string, importStaging fs.FileInfo) error {
	return filepath.WalkDir(src, func(current string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, current)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if importStaging != nil && d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			if d.Name() == importStaging.Name() {
				info, err := d.Info()
				if err != nil {
					return err
				}
				if os.SameFile(info, importStaging) {
					return filepath.SkipDir
				}
			}
			// Only create directories containing files, as in a folder upload.
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not supported: %s", rel)
		}
		cleanRel := cleanLocalModelPath(rel)
		if cleanRel == "" {
			return fmt.Errorf("invalid path %q", rel)
		}
		if cleanRel == "manifest.json" && importStaging == nil {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, filepath.FromSlash(cleanRel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type: %s", rel)
		}
		return copyModelFile(ctx, current, target, info.Mode().Perm())
	})
}

func copyFile(src, dst string, perm fs.FileMode) error {
	return copyModelFile(context.Background(), src, dst, perm)
}

func copyModelFile(ctx context.Context, src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeImportFile(ctx, in, dst, perm)
}

func extractModelArchive(ctx context.Context, archivePath, dst string) error {
	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZipArchive(ctx, archivePath, dst)
	case strings.HasSuffix(lower, ".tar"):
		return extractTarArchive(ctx, archivePath, dst, false)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractTarArchive(ctx, archivePath, dst, true)
	default:
		return fmt.Errorf("unsupported archive format")
	}
}

func extractZipArchive(ctx context.Context, archivePath, dst string) error {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("opening zip archive: %w", err)
	}
	defer reader.Close()
	for _, file := range reader.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if file.FileInfo().Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not supported: %s", file.Name)
		}
		target, err := safeArchiveTarget(dst, file.Name)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return err
		}
		if err := writeImportFile(ctx, rc, target, file.FileInfo().Mode().Perm()); err != nil {
			rc.Close()
			return err
		}
		rc.Close()
	}
	return nil
}

func extractTarArchive(ctx context.Context, archivePath, dst string, gzipped bool) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("opening tar archive: %w", err)
	}
	defer f.Close()
	var reader io.Reader = f
	if gzipped {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("opening gzip archive: %w", err)
		}
		defer gz.Close()
		reader = gz
	}
	tr := tar.NewReader(reader)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tar archive: %w", err)
		}
		target, err := safeArchiveTarget(dst, header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeImportFile(ctx, tr, target, fs.FileMode(header.Mode).Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported archive entry type: %s", header.Name)
		}
	}
	return nil
}

func safeArchiveTarget(root, rawPath string) (string, error) {
	relPath := cleanLocalModelPath(strings.ReplaceAll(rawPath, "\\", "/"))
	if relPath == "" {
		return "", fmt.Errorf("invalid archive path %q", rawPath)
	}
	target := filepath.Join(root, filepath.FromSlash(relPath))
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", fmt.Errorf("invalid archive path %q", rawPath)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid archive path %q", rawPath)
	}
	return target, nil
}

func writeImportFile(ctx context.Context, src io.Reader, dst string, perm fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, contextReader{ctx, src}); err != nil {
		return err
	}
	return out.Close()
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func localModelEntriesSize(entries []LocalModelFile) int64 {
	var total int64
	for _, entry := range entries {
		total += entry.Size
	}
	return total
}

func installPreparedModel(preparedDir, destDir string, overwrite bool) error {
	_, err := os.Lstat(destDir)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if exists && !overwrite {
		return fmt.Errorf("model already exists")
	}
	if err := os.MkdirAll(filepath.Dir(destDir), 0o755); err != nil {
		return err
	}

	var backupDir, backupPath string
	if exists {
		backupDir, err = os.MkdirTemp(filepath.Dir(destDir), ".csghub-model-backup-*")
		if err != nil {
			return fmt.Errorf("creating model backup directory: %w", err)
		}
		backupPath = filepath.Join(backupDir, "previous")
		if err := os.Rename(destDir, backupPath); err != nil {
			_ = os.Remove(backupDir)
			return fmt.Errorf("backing up existing model: %w", err)
		}
	}
	if err := os.Rename(preparedDir, destDir); err != nil {
		installErr := fmt.Errorf("installing model: %w", err)
		if backupDir != "" {
			if restoreErr := os.Rename(backupPath, destDir); restoreErr != nil {
				return errors.Join(installErr, fmt.Errorf("restoring previous model from %s: %w", backupPath, restoreErr))
			}
			_ = os.Remove(backupDir)
		}
		return installErr
	}
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// SaveManifestInDir writes a manifest to a prepared model directory before it is installed.
func SaveManifestInDir(modelDir string, m *LocalModel) error {
	normalizeLocalModel(m)
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return safefile.Write(filepath.Join(modelDir, "manifest.json"), data, 0o644)
}
