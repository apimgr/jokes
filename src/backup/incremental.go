package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// SnapshotFile records the source metadata used to compare an incremental
// snapshot with its full base.
type SnapshotFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	MTime  int64  `json:"mtime"`
	SHA256 string `json:"sha256"`
}

// SnapshotManifest extends the portable manifest with full/incremental
// snapshot metadata. Its common fields remain compatible with VerifyBytes.
type SnapshotManifest struct {
	Version          string         `json:"version"`
	CreatedAt        time.Time      `json:"created_at"`
	CreatedBy        string         `json:"created_by"`
	AppVersion       string         `json:"app_version"`
	Contents         []string       `json:"contents"`
	Encrypted        bool           `json:"encrypted"`
	EncryptionMethod string         `json:"encryption_method,omitempty"`
	Checksum         string         `json:"-"`
	Type             string         `json:"type"`
	SnapshotAt       time.Time      `json:"snapshot_at"`
	SHA256           string         `json:"sha256"`
	BaseBackup       string         `json:"base_backup,omitempty"`
	BaseSHA256       string         `json:"base_sha256,omitempty"`
	Deleted          []string       `json:"deleted,omitempty"`
	Files            []SnapshotFile `json:"files"`
	SourceDriver     string         `json:"source_driver,omitempty"`
	legacyChecksum   bool           `json:"-"`
}

func (manifest *SnapshotManifest) UnmarshalJSON(data []byte) error {
	type canonical SnapshotManifest
	var decoded struct {
		*canonical
		LegacyChecksum string `json:"checksum"`
	}
	decoded.canonical = (*canonical)(manifest)
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if manifest.SHA256 == "" && decoded.LegacyChecksum != "" {
		manifest.SHA256 = decoded.LegacyChecksum
		manifest.legacyChecksum = true
	}
	manifest.Checksum = manifest.SHA256
	return nil
}

// CreateSnapshot builds a full backup with file metadata for later differential
// snapshots. Snapshot time is fixed by the caller for the entire backup run.
func CreateSnapshot(dst string, options BackupOptions, snapshotAt time.Time) (SnapshotManifest, error) {
	if err := normalizeOptions(&options); err != nil {
		return SnapshotManifest{}, err
	}
	entries, err := collectEntries(options)
	if err != nil {
		return SnapshotManifest{}, err
	}
	manifest, data, err := buildSnapshotArchive(entries, options, snapshotAt, "full", "", "", nil,
		entryMetadata(entries, sourceMtimes(options), snapshotAt))
	if err != nil {
		return SnapshotManifest{}, err
	}
	if err := writeAtomicNoReplace(dst, data, 0o600); err != nil {
		return SnapshotManifest{}, fmt.Errorf("write full snapshot: %w", err)
	}
	return manifest, nil
}

// CreateIncremental writes a cumulative differential archive against a verified
// full backup. The destination is atomically replaced so only one daily/hourly
// incremental is retained.
func CreateIncremental(dst, basePath string, options BackupOptions, snapshotAt time.Time) (SnapshotManifest, error) {
	if err := normalizeOptions(&options); err != nil {
		return SnapshotManifest{}, err
	}
	current, err := collectEntries(options)
	if err != nil {
		return SnapshotManifest{}, err
	}
	return createIncrementalFromEntries(dst, basePath, options, snapshotAt, current, sourceMtimes(options))
}

// CreateDailyAndFull collects the source tree once and uses that same snapshot
// and T0 for the daily incremental and following full backup. The daily file is
// written first. A nil incremental result means no previous full was available.
func CreateDailyAndFull(dailyPath, fullPath, basePath string, options BackupOptions, snapshotAt time.Time) (SnapshotManifest, *SnapshotManifest, error) {
	if err := normalizeOptions(&options); err != nil {
		return SnapshotManifest{}, nil, err
	}
	if snapshotAt.IsZero() {
		snapshotAt = time.Now()
	}
	snapshotAt = snapshotAt.UTC().Truncate(time.Second)
	entries, err := collectEntries(options)
	if err != nil {
		return SnapshotManifest{}, nil, err
	}
	mtimes := sourceMtimes(options)
	files := entryMetadata(entries, mtimes, snapshotAt)
	var incremental *SnapshotManifest
	if strings.TrimSpace(basePath) != "" {
		baseData, readErr := readBoundedFile(basePath, normalizedRestoreLimits(Limits{}).MaxArchiveSize+64)
		if readErr == nil {
			matches, matchErr := PasswordMatches(baseData, options.Password)
			if matchErr == nil && matches {
				if _, verifyErr := VerifyBytes(baseData, RestoreOptions{Password: options.Password, Limits: normalizedRestoreLimits(Limits{})}); verifyErr == nil {
					manifest, createErr := createIncrementalFromEntries(dailyPath, basePath, options, snapshotAt, entries, mtimes)
					if createErr != nil {
						return SnapshotManifest{}, nil, createErr
					}
					incremental = &manifest
				}
			}
		}
	}
	fullManifest, archiveData, err := buildSnapshotArchive(entries, options, snapshotAt, "full", "", "", nil, files)
	if err != nil {
		return SnapshotManifest{}, incremental, err
	}
	if err := writeAtomicNoReplace(fullPath, archiveData, 0o600); err != nil {
		return SnapshotManifest{}, incremental, fmt.Errorf("write full snapshot: %w", err)
	}
	return fullManifest, incremental, nil
}

func createIncrementalFromEntries(dst, basePath string, options BackupOptions, snapshotAt time.Time, current []archiveEntry, mtimes map[string]int64) (SnapshotManifest, error) {
	baseData, err := readBoundedFile(basePath, normalizedRestoreLimits(Limits{}).MaxArchiveSize+64)
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("read base backup: %w", err)
	}
	baseLimits := normalizedRestoreLimits(Limits{})
	baseManifest, err := VerifyBytes(baseData, RestoreOptions{Password: options.Password, Limits: baseLimits})
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("verify base backup: %w", err)
	}
	baseHash := baseManifest.SHA256
	if baseHash == "" {
		baseHash = baseManifest.Checksum
	}
	basePlain, _, err := decryptArchive(baseData, options.Password)
	if err != nil {
		return SnapshotManifest{}, err
	}
	baseEntries, err := readArchive(basePlain, normalizedLimits(baseLimits))
	if err != nil {
		return SnapshotManifest{}, err
	}
	baseMeta, err := decodeSnapshotManifest(baseEntries)
	if err != nil {
		return SnapshotManifest{}, err
	}
	if baseMeta.Type != "" && baseMeta.Type != "full" {
		return SnapshotManifest{}, errors.New("incremental base must be a full backup")
	}
	baseFiles := baseMeta.Files
	if len(baseFiles) == 0 {
		baseFiles = entryMetadata(baseEntries, nil, time.Time{})
	}
	currentFiles := entryMetadata(current, mtimes, snapshotAt)
	baseByPath := make(map[string]SnapshotFile, len(baseFiles))
	for _, file := range baseFiles {
		baseByPath[file.Path] = file
	}
	currentByPath := make(map[string]SnapshotFile, len(currentFiles))
	entryByPath := make(map[string]archiveEntry, len(current))
	for index, file := range currentFiles {
		currentByPath[file.Path] = file
		entryByPath[file.Path] = current[index]
	}
	var delta []archiveEntry
	for _, file := range currentFiles {
		old, exists := baseByPath[file.Path]
		if !exists || old.Size != file.Size || old.MTime != file.MTime || old.SHA256 != file.SHA256 {
			delta = append(delta, entryByPath[file.Path])
		}
	}
	var deleted []string
	for name := range baseByPath {
		if _, exists := currentByPath[name]; !exists {
			deleted = append(deleted, name)
		}
	}
	sort.Strings(deleted)
	manifest, data, err := buildSnapshotArchive(delta, options, snapshotAt, "incremental", filepath.Base(basePath), baseHash, deleted, entryMetadata(delta, mtimes, snapshotAt))
	if err != nil {
		return SnapshotManifest{}, err
	}
	if err := replaceAtomic(dst, data, 0o600); err != nil {
		return SnapshotManifest{}, fmt.Errorf("write incremental snapshot: %w", err)
	}
	return manifest, nil
}

// RestoreSnapshot applies an incremental to its sibling full base, publishing
// the combined tree only after all archive and base checks pass.
func RestoreSnapshot(src, dst string, options RestoreOptions) (SnapshotManifest, error) {
	options.Limits = normalizedRestoreLimits(options.Limits)
	data, err := readBoundedFile(src, normalizedLimits(options.Limits).MaxArchiveSize+64)
	if err != nil {
		return SnapshotManifest{}, restoreLimitError(err)
	}
	if _, err := VerifyBytes(data, options); err != nil {
		return SnapshotManifest{}, restoreLimitError(err)
	}
	plain, _, err := decryptArchive(data, options.Password)
	if err != nil {
		return SnapshotManifest{}, err
	}
	entries, err := readArchive(plain, normalizedLimits(options.Limits))
	if err != nil {
		return SnapshotManifest{}, restoreLimitError(err)
	}
	manifest, err := decodeSnapshotManifest(entries)
	if err != nil {
		return SnapshotManifest{}, err
	}
	if manifest.Type != "incremental" {
		full, err := Restore(src, dst, options)
		return snapshotManifestFromBase(full, data), err
	}
	if filepath.Base(manifest.BaseBackup) != manifest.BaseBackup || manifest.BaseBackup == "." || manifest.BaseBackup == "" {
		return SnapshotManifest{}, errors.New("ERR_BASE_MISSING: invalid base_backup path")
	}
	basePath := filepath.Join(filepath.Dir(src), manifest.BaseBackup)
	baseManifest, err := InspectSnapshot(basePath, options)
	if err != nil {
		if strings.Contains(err.Error(), "ERR_RESTORE_LIMIT") {
			return SnapshotManifest{}, err
		}
		return SnapshotManifest{}, fmt.Errorf("ERR_BASE_MISSING: %w", restoreLimitError(err))
	}
	baseDigest := baseManifest.SHA256
	if manifest.legacyChecksum {
		baseDigest, err = hashFile(basePath)
		if err != nil {
			return SnapshotManifest{}, fmt.Errorf("ERR_BASE_MISSING: %w", err)
		}
	}
	if !strings.EqualFold(baseDigest, manifest.BaseSHA256) {
		return SnapshotManifest{}, errors.New("ERR_BASE_CORRUPT: base backup checksum mismatch")
	}
	baseData, err := readBoundedFile(basePath, normalizedRestoreLimits(options.Limits).MaxArchiveSize+64)
	if err != nil {
		if limitErr := restoreLimitError(err); limitErr != err {
			return SnapshotManifest{}, limitErr
		}
		return SnapshotManifest{}, fmt.Errorf("ERR_BASE_MISSING: %w", err)
	}
	basePlain, _, err := decryptArchive(baseData, options.Password)
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("ERR_BASE_CORRUPT: %w", err)
	}
	baseEntries, err := readArchive(basePlain, normalizedLimits(options.Limits))
	if err != nil {
		if limitErr := restoreLimitError(err); limitErr != err {
			return SnapshotManifest{}, limitErr
		}
		return SnapshotManifest{}, fmt.Errorf("ERR_BASE_CORRUPT: %w", err)
	}
	if err := validateCombinedRestoreLimits(baseEntries, entries, options.Limits); err != nil {
		return SnapshotManifest{}, err
	}
	parent := filepath.Dir(filepath.Clean(dst))
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return SnapshotManifest{}, err
	}
	stage, err := os.MkdirTemp(parent, ".incremental-restore-*")
	if err != nil {
		return SnapshotManifest{}, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if _, err := Restore(basePath, stage+"-base", options); err != nil {
		return SnapshotManifest{}, err
	}
	baseTree := stage + "-base"
	defer func() { _ = os.RemoveAll(baseTree) }()
	for _, entry := range entries {
		if entry.name == manifestName {
			continue
		}
		target, err := safeDestination(baseTree, entry.name)
		if err != nil {
			return SnapshotManifest{}, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return SnapshotManifest{}, err
		}
		mode := os.FileMode(entry.mode) & 0o644
		if sensitiveName(entry.name) || mode == 0 {
			mode = 0o600
		}
		if err := os.WriteFile(target, entry.data, mode); err != nil {
			return SnapshotManifest{}, err
		}
	}
	for _, name := range manifest.Deleted {
		target, err := safeDestination(baseTree, name)
		if err != nil {
			return SnapshotManifest{}, err
		}
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return SnapshotManifest{}, err
		}
	}
	if _, err := os.Lstat(dst); err == nil {
		return SnapshotManifest{}, errors.New("restore destination already exists")
	} else if !os.IsNotExist(err) {
		return SnapshotManifest{}, err
	}
	if err := os.Rename(baseTree, dst); err != nil {
		return SnapshotManifest{}, err
	}
	return manifest, nil
}

func validateCombinedRestoreLimits(baseEntries, incrementalEntries []archiveEntry, limits Limits) error {
	limits = normalizedRestoreLimits(limits)
	var expanded int64
	files := 0
	for _, group := range [][]archiveEntry{baseEntries, incrementalEntries} {
		for _, entry := range group {
			if entry.name == manifestName {
				continue
			}
			files++
			if entry.name != "" && len(entry.name) > limits.MaxPathLength {
				return fmt.Errorf("ERR_RESTORE_LIMIT: archive path exceeds max_path_length (%d bytes)", limits.MaxPathLength)
			}
			if int64(len(entry.data)) > limits.MaxExpandedSize-expanded {
				return fmt.Errorf("ERR_RESTORE_LIMIT: combined base and incremental exceed max_expanded_size")
			}
			expanded += int64(len(entry.data))
		}
	}
	if files > limits.MaxFiles {
		return fmt.Errorf("ERR_RESTORE_LIMIT: combined base and incremental exceed max_files")
	}
	return nil
}

// InspectSnapshot validates an archive and returns its snapshot metadata
// without writing the archive contents to disk.
func InspectSnapshot(src string, options RestoreOptions) (SnapshotManifest, error) {
	options.Limits = normalizedRestoreLimits(options.Limits)
	data, err := readBoundedFile(src, normalizedLimits(options.Limits).MaxArchiveSize+64)
	if err != nil {
		return SnapshotManifest{}, restoreLimitError(err)
	}
	base, err := VerifyBytes(data, options)
	if err != nil {
		return SnapshotManifest{}, restoreLimitError(err)
	}
	plain, _, err := decryptArchive(data, options.Password)
	if err != nil {
		return SnapshotManifest{}, err
	}
	entries, err := readArchive(plain, normalizedLimits(options.Limits))
	if err != nil {
		return SnapshotManifest{}, restoreLimitError(err)
	}
	manifest, err := decodeSnapshotManifest(entries)
	if err != nil {
		return SnapshotManifest{}, err
	}
	if manifest.SnapshotAt.IsZero() {
		manifest = snapshotManifestFromBase(base, data)
	}
	return manifest, nil
}

func buildSnapshotArchive(entries []archiveEntry, options BackupOptions, snapshotAt time.Time, kind, baseName, baseHash string, deleted []string, files []SnapshotFile) (SnapshotManifest, []byte, error) {
	if options.ComplianceMode && strings.TrimSpace(options.Password) == "" {
		return SnapshotManifest{}, nil, errors.New("backup refused: encryption password is required in compliance mode")
	}
	if snapshotAt.IsZero() {
		snapshotAt = time.Now()
	}
	snapshotAt = snapshotAt.UTC().Truncate(time.Second)
	if files == nil {
		files = entryMetadata(entries, nil, snapshotAt)
	}
	created := snapshotAt
	manifest := SnapshotManifest{
		Version: "1.0.0", CreatedAt: created, CreatedBy: "operator", AppVersion: options.AppVersion,
		Type: kind, SnapshotAt: snapshotAt, SourceDriver: options.SourceDriver, Files: files, BaseBackup: baseName, BaseSHA256: baseHash, Deleted: deleted,
	}
	for _, entry := range entries {
		manifest.Contents = append(manifest.Contents, entry.name)
	}
	manifest.SHA256 = checksumEntries(entries)
	manifest.Checksum = manifest.SHA256
	if options.Password != "" {
		manifest.Encrypted, manifest.EncryptionMethod = true, "AES-256-GCM"
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return SnapshotManifest{}, nil, err
	}
	archiveEntries := append(append([]archiveEntry(nil), entries...), archiveEntry{name: manifestName, mode: 0o600, data: manifestBytes})
	plain, err := writeTarGzip(archiveEntries)
	if err != nil {
		return SnapshotManifest{}, nil, err
	}
	if options.Password != "" {
		plain, err = encryptArchiveWithBase(plain, options.Password, baseName)
		if err != nil {
			return SnapshotManifest{}, nil, err
		}
	}
	if _, err := VerifyBytes(plain, RestoreOptions{Password: options.Password, Limits: normalizedRestoreLimits(Limits{})}); err != nil {
		return SnapshotManifest{}, nil, err
	}
	return manifest, plain, nil
}

func decodeSnapshotManifest(entries []archiveEntry) (SnapshotManifest, error) {
	for _, entry := range entries {
		if entry.name != manifestName {
			continue
		}
		var manifest SnapshotManifest
		if err := json.Unmarshal(entry.data, &manifest); err != nil {
			return SnapshotManifest{}, err
		}
		return manifest, nil
	}
	return SnapshotManifest{}, errors.New("backup manifest is missing")
}

func entryMetadata(entries []archiveEntry, mtimes map[string]int64, fallback time.Time) []SnapshotFile {
	files := make([]SnapshotFile, 0, len(entries))
	for _, entry := range entries {
		if entry.name == manifestName {
			continue
		}
		hash := sha256.Sum256(entry.data)
		mtime := int64(0)
		if value, ok := mtimes[entry.name]; ok {
			mtime = value
		} else if !fallback.IsZero() {
			mtime = fallback.Unix()
		}
		files = append(files, SnapshotFile{Path: entry.name, Size: int64(len(entry.data)), MTime: mtime, SHA256: hex.EncodeToString(hash[:])})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files
}

func sourceMtimes(options BackupOptions) map[string]int64 {
	result := make(map[string]int64)
	addPath := func(base, rel, archiveName string) {
		root := filepath.Join(base, rel)
		info, err := os.Lstat(root)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return
		}
		if !info.IsDir() {
			result[archiveName] = info.ModTime().Unix()
			return
		}
		_ = filepath.WalkDir(root, func(filename string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
				return walkErr
			}
			fileInfo, err := entry.Info()
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, filename)
			if err == nil {
				result[path.Join(archiveName, filepath.ToSlash(relative))] = fileInfo.ModTime().Unix()
			}
			return err
		})
	}
	dropInRelative, err := configDropInBackupPath(options.ConfigDir)
	if err == nil {
		for _, relative := range []string{"server.yml", "secrets.yml", "template"} {
			addPath(options.ConfigDir, relative, filepath.ToSlash(relative))
		}
		addPath(options.ConfigDir, dropInRelative, "server.d")
	}
	if options.DataDir != "" {
		addPath(options.DataDir, "assets", "assets")
	}
	if options.IncludeSSL {
		addPath(options.ConfigDir, "ssl", "ssl")
	}
	if options.DatabasePath != "" {
		if info, err := os.Stat(options.DatabasePath); err == nil {
			result["server.db"] = info.ModTime().Unix()
		}
	}
	for _, filename := range options.ExtraFiles {
		if info, err := os.Stat(filename); err == nil {
			result[path.Join("ssl-external", filepath.Base(filename))] = info.ModTime().Unix()
		}
	}
	if options.IncludeData && options.DataDir != "" {
		addPath(options.DataDir, ".", "data")
	}
	return result
}

func replaceAtomic(filename string, data []byte, mode os.FileMode) error {
	directory := filepath.Dir(filename)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".incremental-*.tmp")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() { _ = os.Remove(temporary) }()
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temporary, filename)
}

func hashFile(filename string) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func snapshotManifestFromBase(manifest Manifest, data []byte) SnapshotManifest {
	digest := manifest.SHA256
	if digest == "" {
		hash := sha256.Sum256(data)
		digest = hex.EncodeToString(hash[:])
	}
	return SnapshotManifest{
		Version: manifest.Version, CreatedAt: manifest.CreatedAt, CreatedBy: manifest.CreatedBy,
		AppVersion: manifest.AppVersion, Contents: manifest.Contents, Encrypted: manifest.Encrypted,
		EncryptionMethod: manifest.EncryptionMethod, Checksum: digest, Type: "full",
		SnapshotAt: manifest.CreatedAt, SHA256: digest, SourceDriver: manifest.SourceDriver, Files: manifest.Files,
	}
}
