// Package backup creates and validates portable application backup archives.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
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
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"gopkg.in/yaml.v3"
)

const (
	manifestName       = "manifest.json"
	archiveMagic       = "BKUP1"
	argonTime          = 3
	argonMemory        = 64 * 1024
	argonThreads       = 4
	argonMinMemory     = 8 * 1024
	argonMaxMemory     = 64 * 1024
	argonMinTime       = 1
	argonMaxTime       = 3
	argonMinThreads    = 1
	argonMaxThreads    = 4
	argonKeyLen        = 32
	defaultMaxArchive  = 1 << 30
	defaultMaxExpanded = 4 << 30
	defaultMaxFiles    = 10000
	defaultMaxFileSize = 512 << 20
	defaultMaxRatio    = 100
	restoreMaxArchive  = 20 << 30
	restoreMaxExpanded = 50 << 30
	restoreMaxFiles    = 1_000_000
)

// BackupOptions selects backup inputs and encryption policy. DatabasePath is used
// only when SourceDriver is SQLite; remote database contents and local caches
// are excluded.
type BackupOptions struct {
	ConfigDir    string
	DataDir      string
	DatabasePath string
	SourceDriver string
	AppSecrets   map[string]string
	// ExtraFiles adds explicitly referenced files, such as external TLS
	// certificates and keys. Each file is stored as extra/<base name>; duplicate
	// base names are rejected so the mapping remains deterministic.
	ExtraFiles     []string
	IncludeData    bool
	IncludeSSL     bool
	Password       string
	ComplianceMode bool
	AppVersion     string
	CreatedAt      time.Time
}

// Limits bound archive parsing and extraction before any destination is written.
type Limits struct {
	MaxArchiveSize  int64
	MaxExpandedSize int64
	MaxFiles        int
	MaxFileSize     int64
	MaxRatio        int64
	MaxPathLength   int
}

// RestoreOptions controls decryption and bounded extraction.
type RestoreOptions struct {
	Password string
	Limits   Limits
}

// Manifest describes the verified contents of an archive. Checksum covers the
// ordered names and SHA-256 digests of every non-manifest file.
type Manifest struct {
	Version          string         `json:"version"`
	CreatedAt        time.Time      `json:"created_at"`
	CreatedBy        string         `json:"created_by"`
	AppVersion       string         `json:"app_version"`
	Contents         []string       `json:"contents"`
	Encrypted        bool           `json:"encrypted"`
	EncryptionMethod string         `json:"encryption_method,omitempty"`
	Checksum         string         `json:"-"`
	SHA256           string         `json:"sha256"`
	Type             string         `json:"type"`
	SnapshotAt       time.Time      `json:"snapshot_at"`
	Files            []SnapshotFile `json:"files"`
	SourceDriver     string         `json:"source_driver,omitempty"`
	BaseBackup       string         `json:"base_backup,omitempty"`
	BaseSHA256       string         `json:"base_sha256,omitempty"`
	Deleted          []string       `json:"deleted,omitempty"`
	legacyChecksum   bool           `json:"-"`
}

func (manifest *Manifest) UnmarshalJSON(data []byte) error {
	type canonical Manifest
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

type archiveEntry struct {
	name string
	mode int64
	data []byte
}

// Create builds a verified archive in memory and atomically writes it to dst.
// Existing destination files are not overwritten.
func Create(dst string, options BackupOptions) (Manifest, error) {
	if err := normalizeOptions(&options); err != nil {
		return Manifest{}, err
	}
	if options.ComplianceMode && strings.TrimSpace(options.Password) == "" {
		return Manifest{}, errors.New("backup refused: backup.encryption.password is required in compliance mode")
	}
	entries, err := collectEntries(options)
	if err != nil {
		return Manifest{}, err
	}
	manifest, archiveBytes, err := buildArchive(entries, options)
	if err != nil {
		return Manifest{}, err
	}
	if _, err := VerifyBytes(archiveBytes, RestoreOptions{Password: options.Password, Limits: normalizedRestoreLimits(Limits{})}); err != nil {
		return Manifest{}, fmt.Errorf("verify new backup: %w", err)
	}
	if err := writeAtomicNoReplace(dst, archiveBytes, 0o600); err != nil {
		return Manifest{}, fmt.Errorf("write backup: %w", err)
	}
	return manifest, nil
}

// Build returns a verified archive byte slice. This is useful to callers that
// need to apply their own retention and audit policy before publishing a file.
func Build(options BackupOptions) ([]byte, Manifest, error) {
	if err := normalizeOptions(&options); err != nil {
		return nil, Manifest{}, err
	}
	if options.ComplianceMode && strings.TrimSpace(options.Password) == "" {
		return nil, Manifest{}, errors.New("backup refused: backup.encryption.password is required in compliance mode")
	}
	entries, err := collectEntries(options)
	if err != nil {
		return nil, Manifest{}, err
	}
	manifest, data, err := buildArchive(entries, options)
	if err != nil {
		return nil, Manifest{}, err
	}
	if _, err := VerifyBytes(data, RestoreOptions{Password: options.Password, Limits: normalizedRestoreLimits(Limits{})}); err != nil {
		return nil, Manifest{}, fmt.Errorf("verify new backup: %w", err)
	}
	return data, manifest, nil
}

func normalizeOptions(options *BackupOptions) error {
	driver := strings.ToLower(strings.TrimSpace(options.SourceDriver))
	switch driver {
	case "", "sqlite":
		driver = "sqlite"
	case "libsql", "turso":
		driver = "libsql"
	case "postgres", "postgresql", "pgx":
		driver = "postgres"
	case "mysql", "mariadb":
		driver = "mysql"
	case "mssql", "sqlserver", "sql_server":
		driver = "mssql"
	default:
		return fmt.Errorf("unsupported backup source driver %q", options.SourceDriver)
	}
	options.SourceDriver = driver
	return nil
}

// VerifyBytes decrypts if required, checks all resource limits, parses the
// manifest, and verifies every archived content digest without writing files.
func VerifyBytes(data []byte, options RestoreOptions) (Manifest, error) {
	limits := normalizedLimits(options.Limits)
	if int64(len(data)) > limits.MaxArchiveSize+64 {
		return Manifest{}, errors.New("backup archive exceeds max_archive_size")
	}
	plain, encrypted, err := decryptArchive(data, options.Password)
	if err != nil {
		return Manifest{}, err
	}
	entries, err := readArchive(plain, limits)
	if err != nil {
		return Manifest{}, err
	}
	manifest, err := validateManifest(entries)
	if err != nil {
		return Manifest{}, err
	}
	if manifest.Encrypted != encrypted {
		return Manifest{}, errors.New("backup manifest encryption flag does not match archive")
	}
	if encrypted && manifest.EncryptionMethod != "AES-256-GCM" {
		return Manifest{}, errors.New("backup manifest encryption method is invalid")
	}
	return manifest, nil
}

// IsEncryptedFile reports whether filename begins with the backup encryption
// envelope marker without reading the archive body into memory.
func IsEncryptedFile(filename string) (bool, error) {
	file, err := os.Open(filename)
	if err != nil {
		return false, fmt.Errorf("open backup: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("backup is not a regular file")
	}
	header := make([]byte, len(archiveMagic))
	count, err := io.ReadFull(file, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	return count == len(archiveMagic) && string(header) == archiveMagic, nil
}

// Restore extracts a verified archive under an empty destination directory.
// It stages the entire tree beside dst and publishes it with one rename, so a
// failed extraction never leaves a partially restored tree. Existing, nonempty
// destinations are rejected and must be moved aside by the caller.
func Restore(src, dst string, options RestoreOptions) (Manifest, error) {
	options.Limits = normalizedRestoreLimits(options.Limits)
	data, err := readBoundedFile(src, normalizedLimits(options.Limits).MaxArchiveSize+64)
	if err != nil {
		return Manifest{}, restoreLimitError(err)
	}
	manifest, err := VerifyBytes(data, options)
	if err != nil {
		return Manifest{}, restoreLimitError(err)
	}
	plain, _, err := decryptArchive(data, options.Password)
	if err != nil {
		return Manifest{}, err
	}
	entries, err := readArchive(plain, normalizedLimits(options.Limits))
	if err != nil {
		return Manifest{}, restoreLimitError(err)
	}
	dst, err = filepath.Abs(filepath.Clean(dst))
	if err != nil {
		return Manifest{}, fmt.Errorf("resolve restore destination: %w", err)
	}
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("create restore parent: %w", err)
	}
	if _, err := os.Lstat(dst); err == nil {
		return Manifest{}, errors.New("restore destination already exists")
	} else if !os.IsNotExist(err) {
		return Manifest{}, fmt.Errorf("inspect restore destination: %w", err)
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("reserve restore destination: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(dst)
		}
	}()
	stage, err := os.MkdirTemp(dst, ".restore-*")
	if err != nil {
		return Manifest{}, fmt.Errorf("create restore staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := os.Chmod(stage, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("secure restore staging directory: %w", err)
	}
	for _, entry := range entries {
		if entry.name == manifestName {
			continue
		}
		target, err := safeDestination(stage, entry.name)
		if err != nil {
			return Manifest{}, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return Manifest{}, fmt.Errorf("create restored directory: %w", err)
		}
		mode := os.FileMode(entry.mode) & 0o644
		if sensitiveName(entry.name) {
			mode = 0o600
		}
		if mode == 0 {
			mode = 0o600
		}
		if err := os.WriteFile(target, entry.data, mode); err != nil {
			return Manifest{}, fmt.Errorf("write restored file %s: %w", entry.name, err)
		}
	}
	stagedEntries, err := os.ReadDir(stage)
	if err != nil {
		return Manifest{}, fmt.Errorf("read staged restore: %w", err)
	}
	for _, entry := range stagedEntries {
		if err := os.Rename(filepath.Join(stage, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
			return Manifest{}, fmt.Errorf("publish restored entry %s: %w", entry.Name(), err)
		}
	}
	published = true
	return manifest, nil
}

func collectEntries(options BackupOptions) ([]archiveEntry, error) {
	if strings.TrimSpace(options.ConfigDir) == "" {
		return nil, errors.New("config directory is required")
	}
	var entries []archiveEntry
	configBase := filepath.Clean(options.ConfigDir)
	if info, err := os.Lstat(filepath.Join(configBase, "server.yml")); err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = errors.New("server.yml is not a regular file")
		}
		return nil, fmt.Errorf("required server.yml is unavailable: %w", err)
	}
	dropInRelative, err := configDropInBackupPath(configBase)
	if err != nil {
		return nil, err
	}
	for _, relative := range []string{"server.yml", "secrets.yml", "template", "security"} {
		if err := appendPath(&entries, configBase, relative, filepath.ToSlash(relative)); err != nil {
			return nil, err
		}
	}
	if options.DataDir != "" {
		if err := appendPath(&entries, filepath.Clean(options.DataDir), "assets", "assets"); err != nil {
			return nil, err
		}
	}
	if err := appendPath(&entries, configBase, dropInRelative, "server.d"); err != nil {
		return nil, err
	}
	if options.IncludeSSL {
		if err := appendPath(&entries, configBase, "ssl", "ssl"); err != nil {
			return nil, err
		}
	}
	if options.DatabasePath != "" && options.SourceDriver == "sqlite" {
		if err := appendFile(&entries, options.DatabasePath, "server.db"); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	if options.AppSecrets != nil {
		data, err := json.Marshal(options.AppSecrets)
		if err != nil {
			return nil, fmt.Errorf("encode application secrets for backup: %w", err)
		}
		entries = append(entries, archiveEntry{name: "app_secrets.json", mode: 0o600, data: data})
	}
	extraNames := make(map[string]struct{}, len(options.ExtraFiles))
	for _, filename := range options.ExtraFiles {
		if strings.TrimSpace(filename) == "" {
			return nil, errors.New("extra backup file path cannot be empty")
		}
		name := filepath.Base(filepath.Clean(filename))
		if name == "." || name == string(filepath.Separator) || name == "" {
			return nil, fmt.Errorf("invalid extra backup file path %q", filename)
		}
		if _, exists := extraNames[name]; exists {
			return nil, fmt.Errorf("duplicate extra backup file name %q", name)
		}
		extraNames[name] = struct{}{}
		if err := appendFile(&entries, filename, path.Join("ssl-external", name)); err != nil {
			return nil, err
		}
	}
	if options.IncludeData && options.DataDir != "" {
		if err := appendPath(&entries, filepath.Clean(options.DataDir), ".", "data"); err != nil {
			return nil, err
		}
	}
	if len(entries) == 0 {
		return nil, errors.New("no backup files were found")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries, nil
}

func configDropInBackupPath(configDir string) (string, error) {
	current := filepath.Join(configDir, "server.d")
	legacy := filepath.Join(configDir, "yaml.d")
	if _, err := os.Lstat(current); err == nil {
		return "server.d", nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if _, err := os.Lstat(legacy); os.IsNotExist(err) {
		return "server.d", nil
	} else if err != nil {
		return "", err
	}
	if err := os.Rename(legacy, current); err == nil {
		return "server.d", nil
	}
	if _, err := os.ReadDir(legacy); err != nil {
		return "", fmt.Errorf("resolve legacy configuration drop-ins: %w", err)
	}
	return "yaml.d", nil
}

func appendPath(entries *[]archiveEntry, base, relative, archiveName string) error {
	full := filepath.Join(base, relative)
	info, err := os.Lstat(full)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect backup path %s: %w", relative, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink in backup path %s", relative)
	}
	if !info.IsDir() {
		return appendFile(entries, full, archiveName)
	}
	err = filepath.WalkDir(full, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink in backup path %s", current)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("refusing non-regular backup file %s", current)
		}
		rel, err := filepath.Rel(full, current)
		if err != nil {
			return err
		}
		name := path.Join(filepath.ToSlash(archiveName), filepath.ToSlash(rel))
		return appendFile(entries, current, name)
	})
	if err != nil {
		return fmt.Errorf("walk backup path %s: %w", relative, err)
	}
	return nil
}

func appendFile(entries *[]archiveEntry, filename, archiveName string) error {
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular backup file %s", filename)
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("read backup input %s: %w", filename, err)
	}
	if archiveName == "server.yml" || archiveName == "secrets.yml" || strings.HasPrefix(archiveName, "server.d/") || strings.HasPrefix(archiveName, "yaml.d/") {
		data, err = redactBackupConfigSecrets(data)
		if err != nil {
			return fmt.Errorf("redact backup configuration %s: %w", archiveName, err)
		}
	}
	mode := int64(info.Mode().Perm() & 0o644)
	if sensitiveName(archiveName) {
		mode = 0o600
	}
	*entries = append(*entries, archiveEntry{name: path.Clean(archiveName), mode: mode, data: data})
	return nil
}

func redactBackupConfigSecrets(data []byte) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	root := documentRoot(&document)
	server := yamlMapValue(root, "server")
	if token := yamlMapValue(server, "token"); token != nil && token.Kind == yaml.ScalarNode {
		token.Value = ""
	}
	for _, backup := range []*yaml.Node{yamlMapValue(server, "backup"), yamlMapValue(root, "backup")} {
		if backup == nil {
			continue
		}
		if password := yamlMapValue(backup, "encryption_password"); password != nil && password.Kind == yaml.ScalarNode {
			password.Value = ""
		}
		if encryption := yamlMapValue(backup, "encryption"); encryption != nil {
			if password := yamlMapValue(encryption, "password"); password != nil && password.Kind == yaml.ScalarNode {
				password.Value = ""
			}
		}
	}
	return yaml.Marshal(&document)
}

func buildArchive(entries []archiveEntry, options BackupOptions) (Manifest, []byte, error) {
	created := options.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC().Truncate(time.Second)
	} else {
		created = created.UTC().Truncate(time.Second)
	}
	manifest := Manifest{Version: "1.0.0", CreatedAt: created, CreatedBy: "operator", AppVersion: options.AppVersion, Type: "full", SnapshotAt: created, SourceDriver: options.SourceDriver, Files: entryMetadata(entries, sourceMtimes(options), created)}
	for _, entry := range entries {
		manifest.Contents = append(manifest.Contents, entry.name)
	}
	manifest.SHA256 = checksumEntries(entries)
	manifest.Checksum = manifest.SHA256
	if options.Password != "" {
		manifest.Encrypted = true
		manifest.EncryptionMethod = "AES-256-GCM"
	}
	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, nil, err
	}
	entries = append(entries, archiveEntry{name: manifestName, mode: 0o600, data: manifestBytes})
	plain, err := writeTarGzip(entries)
	if err != nil {
		return Manifest{}, nil, err
	}
	if options.Password != "" {
		plain, err = encryptArchive(plain, options.Password)
		if err != nil {
			return Manifest{}, nil, err
		}
	}
	return manifest, plain, nil
}

func writeTarGzip(entries []archiveEntry) ([]byte, error) {
	var output bytes.Buffer
	compressor := gzip.NewWriter(&output)
	compressor.ModTime = time.Unix(0, 0)
	writer := tar.NewWriter(compressor)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Mode: entry.mode, Size: int64(len(entry.data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatUSTAR}
		if err := writer.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := writer.Write(entry.data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if err := compressor.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func encryptArchive(plain []byte, password string) ([]byte, error) {
	return encryptArchiveWithBase(plain, password, "")
}

func encryptArchiveWithBase(plain []byte, password, baseBackup string) ([]byte, error) {
	if len(baseBackup) > 255 || !utf8.ValidString(baseBackup) || strings.ContainsAny(baseBackup, `/\\`) || baseBackup == "." || baseBackup == ".." {
		return nil, errors.New("invalid incremental base backup name")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	defer zero(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	keyID := archiveKeyID(key)
	var parameters [12]byte
	binary.BigEndian.PutUint32(parameters[0:4], argonMemory)
	binary.BigEndian.PutUint32(parameters[4:8], argonTime)
	binary.BigEndian.PutUint32(parameters[8:12], uint32(argonThreads))
	header := make([]byte, 0, 55+len(baseBackup))
	header = append(header, []byte(archiveMagic)...)
	header = append(header, salt...)
	header = append(header, parameters[:]...)
	header = append(header, nonce...)
	header = append(header, keyID...)
	header = append(header, byte(len(baseBackup)>>8), byte(len(baseBackup)))
	header = append(header, []byte(baseBackup)...)
	sealed := aead.Seal(nil, nonce, plain, header)
	result := make([]byte, 0, len(header)+len(sealed))
	result = append(result, header...)
	result = append(result, sealed...)
	return result, nil
}

func decryptArchive(data []byte, password string) ([]byte, bool, error) {
	if !bytes.HasPrefix(data, []byte(archiveMagic)) {
		return data, false, nil
	}
	headerLen := 55
	if len(data) < headerLen+16 {
		return nil, true, errors.New("encrypted backup is truncated")
	}
	if password == "" {
		return nil, true, errors.New("encrypted backup requires a restore password")
	}
	header, err := parseArchiveHeader(data)
	if err != nil {
		return nil, true, err
	}
	key := argon2.IDKey([]byte(password), header.salt, header.iterations, header.memory, uint8(header.parallelism), argonKeyLen)
	defer zero(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, true, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, true, err
	}
	plain, err := aead.Open(nil, header.nonce, data[header.length:], data[:header.length])
	if err != nil {
		return nil, true, errors.New("backup decryption failed; password may be incorrect or archive corrupted")
	}
	if !hmac.Equal(header.keyID, archiveKeyID(key)) {
		return nil, true, errors.New("backup decryption failed; password may be incorrect or archive corrupted")
	}
	return plain, true, nil
}

// PasswordMatches reports whether password derives the key ID in an encrypted
// backup header, without decrypting or reading the archive manifest.
func PasswordMatches(data []byte, password string) (bool, error) {
	if !bytes.HasPrefix(data, []byte(archiveMagic)) {
		return password == "", nil
	}
	if strings.TrimSpace(password) == "" {
		return false, errors.New("encrypted backup requires a password")
	}
	header, err := parseArchiveHeader(data)
	if err != nil {
		return false, err
	}
	key := argon2.IDKey([]byte(password), header.salt, header.iterations, header.memory, uint8(header.parallelism), argonKeyLen)
	defer zero(key)
	return hmac.Equal(header.keyID, archiveKeyID(key)), nil
}

// EncryptedBaseBackup returns the cleartext base filename recorded in an
// encrypted archive header. A full archive has an empty base filename.
func EncryptedBaseBackup(data []byte) (string, bool, error) {
	if !bytes.HasPrefix(data, []byte(archiveMagic)) {
		return "", false, nil
	}
	header, err := parseArchiveHeader(data)
	if err != nil {
		return "", true, err
	}
	return header.baseName, true, nil
}

func archiveKeyID(key []byte) []byte {
	hash := hmac.New(sha256.New, key)
	_, _ = io.WriteString(hash, "key-id")
	encoded := make([]byte, hex.EncodedLen(4))
	hex.Encode(encoded, hash.Sum(nil)[:4])
	return encoded
}

type archiveHeader struct {
	salt        []byte
	memory      uint32
	iterations  uint32
	parallelism uint32
	nonce       []byte
	keyID       []byte
	baseName    string
	length      int
}

func parseArchiveHeader(data []byte) (archiveHeader, error) {
	if len(data) < 55+16 || string(data[:min(len(data), len(archiveMagic))]) != archiveMagic {
		return archiveHeader{}, errors.New("encrypted backup header is truncated")
	}
	offset := len(archiveMagic)
	header := archiveHeader{salt: data[offset : offset+16]}
	offset += 16
	header.memory = binary.BigEndian.Uint32(data[offset : offset+4])
	offset += 4
	header.iterations = binary.BigEndian.Uint32(data[offset : offset+4])
	offset += 4
	header.parallelism = binary.BigEndian.Uint32(data[offset : offset+4])
	offset += 4
	if header.memory < argonMinMemory || header.memory > argonMaxMemory || header.iterations < argonMinTime || header.iterations > argonMaxTime || header.parallelism < argonMinThreads || header.parallelism > argonMaxThreads || header.memory < 8*header.parallelism {
		return archiveHeader{}, errors.New("encrypted backup has unsafe key derivation parameters")
	}
	header.nonce = data[offset : offset+12]
	offset += 12
	header.keyID = data[offset : offset+8]
	if !lowerHex(header.keyID) {
		return archiveHeader{}, errors.New("encrypted backup key_id is invalid")
	}
	offset += 8
	baseLength := int(binary.BigEndian.Uint16(data[offset : offset+2]))
	offset += 2
	if baseLength > 255 || len(data) < offset+baseLength+16 {
		return archiveHeader{}, errors.New("encrypted backup base header is truncated or oversized")
	}
	base := data[offset : offset+baseLength]
	if !utf8.Valid(base) {
		return archiveHeader{}, errors.New("encrypted backup base name is not UTF-8")
	}
	header.baseName = string(base)
	if header.baseName != "" && (filepath.Base(header.baseName) != header.baseName || strings.ContainsAny(header.baseName, `/\\`) || header.baseName == "." || header.baseName == "..") {
		return archiveHeader{}, errors.New("encrypted backup base name is invalid")
	}
	header.length = offset + baseLength
	return header, nil
}

func lowerHex(value []byte) bool {
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func readArchive(data []byte, limits Limits) ([]archiveEntry, error) {
	if int64(len(data)) > limits.MaxArchiveSize {
		return nil, errors.New("backup archive exceeds max_archive_size")
	}
	compressedSize := int64(len(data))
	compressor, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("open gzip backup: %w", err)
	}
	defer func() { _ = compressor.Close() }()
	reader := tar.NewReader(compressor)
	var entries []archiveEntry
	var expanded int64
	for count := 0; ; count++ {
		header, err := reader.Next()
		if err == io.EOF {
			if _, drainErr := io.Copy(io.Discard, compressor); drainErr != nil {
				return nil, fmt.Errorf("verify gzip checksum: %w", drainErr)
			}
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read backup tar: %w", err)
		}
		if count >= limits.MaxFiles {
			return nil, errors.New("backup archive exceeds max_files")
		}
		name, err := cleanArchiveName(header.Name)
		if err != nil {
			return nil, err
		}
		if limits.MaxPathLength > 0 && len(name) > limits.MaxPathLength {
			return nil, fmt.Errorf("ERR_RESTORE_LIMIT: archive path exceeds max_path_length (%d bytes)", limits.MaxPathLength)
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != 0 {
			return nil, fmt.Errorf("unsupported archive entry type for %s", name)
		}
		if header.Size < 0 || (limits.MaxFileSize > 0 && header.Size > limits.MaxFileSize) {
			return nil, fmt.Errorf("backup file exceeds max_file_size: %s", name)
		}
		expanded += header.Size
		if expanded > limits.MaxExpandedSize {
			return nil, errors.New("backup archive exceeds max_expanded_size")
		}
		if limits.MaxRatio > 0 && compressedSize > 0 && expanded > compressedSize*limits.MaxRatio {
			return nil, errors.New("backup archive exceeds max_ratio")
		}
		if _, exists := findEntry(entries, name); exists {
			return nil, fmt.Errorf("duplicate archive path %s", name)
		}
		fileData, err := io.ReadAll(io.LimitReader(reader, header.Size+1))
		if err != nil {
			return nil, fmt.Errorf("read backup file %s: %w", name, err)
		}
		if int64(len(fileData)) != header.Size {
			return nil, fmt.Errorf("read backup file %s: unexpected size", name)
		}
		entries = append(entries, archiveEntry{name: name, mode: header.Mode, data: fileData})
	}
	return entries, nil
}

func validateManifest(entries []archiveEntry) (Manifest, error) {
	entry, ok := findEntry(entries, manifestName)
	if !ok {
		return Manifest{}, errors.New("backup manifest is missing")
	}
	var manifest Manifest
	if err := json.Unmarshal(entry.data, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("parse backup manifest: %w", err)
	}
	if manifest.Version != "1.0.0" || manifest.CreatedAt.IsZero() || strings.TrimSpace(manifest.CreatedBy) == "" {
		return Manifest{}, errors.New("backup manifest metadata is invalid")
	}
	if manifest.SourceDriver != "" {
		options := BackupOptions{SourceDriver: manifest.SourceDriver}
		if err := normalizeOptions(&options); err != nil || options.SourceDriver != manifest.SourceDriver {
			return Manifest{}, errors.New("backup manifest source_driver is invalid")
		}
	}
	content := make([]archiveEntry, 0, len(entries)-1)
	for _, item := range entries {
		if item.name != manifestName {
			content = append(content, item)
		}
	}
	if checksumEntries(content) != manifest.SHA256 && (!manifest.legacyChecksum || legacyChecksumEntries(content) != manifest.Checksum) {
		return Manifest{}, errors.New("backup manifest checksum does not match contents")
	}
	if !manifest.legacyChecksum {
		if manifest.Type != "full" && manifest.Type != "incremental" || manifest.SnapshotAt.IsZero() || len(manifest.Files) != len(content) {
			return Manifest{}, errors.New("backup manifest snapshot metadata is invalid")
		}
		byName := make(map[string]archiveEntry, len(content))
		for _, item := range content {
			byName[item.name] = item
		}
		for _, file := range manifest.Files {
			item, exists := byName[file.Path]
			if !exists || file.Size != int64(len(item.data)) {
				return Manifest{}, errors.New("backup manifest file metadata does not match contents")
			}
			digest := sha256.Sum256(item.data)
			if !strings.EqualFold(file.SHA256, hex.EncodeToString(digest[:])) {
				return Manifest{}, errors.New("backup manifest file metadata does not match contents")
			}
			delete(byName, file.Path)
		}
		if len(byName) != 0 {
			return Manifest{}, errors.New("backup manifest file metadata does not match contents")
		}
	}
	manifest.Checksum = manifest.SHA256
	if manifest.SHA256 == "" {
		manifest.SHA256 = manifest.Checksum
	}
	wantNames := append([]string(nil), manifest.Contents...)
	gotNames := make([]string, 0, len(content))
	for _, item := range content {
		gotNames = append(gotNames, item.name)
	}
	sort.Strings(wantNames)
	sort.Strings(gotNames)
	if len(wantNames) != len(gotNames) {
		return Manifest{}, errors.New("backup manifest content list does not match archive")
	}
	for index := range wantNames {
		if wantNames[index] != gotNames[index] {
			return Manifest{}, errors.New("backup manifest content list does not match archive")
		}
	}
	return manifest, nil
}

func checksumEntries(entries []archiveEntry) string {
	ordered := append([]archiveEntry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].name < ordered[j].name })
	hash := sha256.New()
	for _, entry := range ordered {
		if entry.name == manifestName {
			continue
		}
		digest := sha256.Sum256(entry.data)
		_, _ = io.WriteString(hash, hex.EncodeToString(digest[:])+"  "+entry.name+"\n")
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func legacyChecksumEntries(entries []archiveEntry) string {
	ordered := append([]archiveEntry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].name < ordered[j].name })
	hash := sha256.New()
	for _, entry := range ordered {
		if entry.name == manifestName {
			continue
		}
		digest := sha256.Sum256(entry.data)
		_, _ = io.WriteString(hash, entry.name+"\x00"+hex.EncodeToString(digest[:])+"\n")
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil))
}

func cleanArchiveName(value string) (string, error) {
	if strings.Contains(value, "\\") || strings.HasPrefix(value, "/") || path.IsAbs(value) {
		return "", fmt.Errorf("unsafe archive path %q", value)
	}
	clean := path.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != value {
		return "", fmt.Errorf("unsafe archive path %q", value)
	}
	return clean, nil
}

func safeDestination(root, name string) (string, error) {
	clean, err := cleanArchiveName(name)
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, filepath.FromSlash(clean))
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe restore path %q", name)
	}
	return target, nil
}

func findEntry(entries []archiveEntry, name string) (archiveEntry, bool) {
	for _, entry := range entries {
		if entry.name == name {
			return entry, true
		}
	}
	return archiveEntry{}, false
}

func normalizedLimits(limits Limits) Limits {
	if limits.MaxArchiveSize <= 0 {
		limits.MaxArchiveSize = defaultMaxArchive
	}
	if limits.MaxExpandedSize <= 0 {
		limits.MaxExpandedSize = defaultMaxExpanded
	}
	if limits.MaxFiles <= 0 {
		limits.MaxFiles = defaultMaxFiles
	}
	if limits.MaxFileSize == 0 {
		limits.MaxFileSize = defaultMaxFileSize
	}
	if limits.MaxPathLength <= 0 {
		limits.MaxPathLength = 4096
	}
	if limits.MaxRatio == 0 {
		limits.MaxRatio = defaultMaxRatio
	}
	return limits
}

func normalizedRestoreLimits(limits Limits) Limits {
	if limits.MaxArchiveSize <= 0 {
		limits.MaxArchiveSize = restoreMaxArchive
	}
	if limits.MaxExpandedSize <= 0 {
		limits.MaxExpandedSize = restoreMaxExpanded
	}
	if limits.MaxFiles <= 0 {
		limits.MaxFiles = restoreMaxFiles
	}
	if limits.MaxPathLength <= 0 {
		limits.MaxPathLength = 4096
	}
	limits.MaxFileSize = -1
	limits.MaxRatio = -1
	return limits
}

func restoreLimitError(err error) error {
	if err == nil || strings.Contains(err.Error(), "ERR_RESTORE_LIMIT") {
		return err
	}
	for _, limit := range []string{"max_archive_size", "max_expanded_size", "max_files", "max_file_size", "max_path_length"} {
		if strings.Contains(err.Error(), "exceeds "+limit) {
			return fmt.Errorf("ERR_RESTORE_LIMIT: %w", err)
		}
	}
	return err
}

func sensitiveName(name string) bool {
	base := strings.ToLower(path.Base(name))
	return base == "secrets.yml" || base == "server.db" || base == "app_secrets.json" || strings.Contains(base, "key") || strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".enc")
}

func readBoundedFile(filename string, maximum int64) ([]byte, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("open backup: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maximum {
		return nil, errors.New("backup archive exceeds max_archive_size or is not a regular file")
	}
	return io.ReadAll(io.LimitReader(file, maximum+1))
}

func writeAtomicNoReplace(filename string, data []byte, mode os.FileMode) error {
	filename = filepath.Clean(filename)
	parent := filepath.Dir(filename)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.CreateTemp(parent, ".backup-*")
	if err != nil {
		return err
	}
	stageName := stage.Name()
	defer func() { _ = os.Remove(stageName) }()
	if err := stage.Chmod(mode); err != nil {
		_ = stage.Close()
		return err
	}
	if _, err := stage.Write(data); err != nil {
		_ = stage.Close()
		return err
	}
	if err := stage.Sync(); err != nil {
		_ = stage.Close()
		return err
	}
	if err := stage.Close(); err != nil {
		return err
	}
	if err := os.Link(stageName, filename); err != nil {
		return fmt.Errorf("publish backup without replacing existing file: %w", err)
	}
	return nil
}

func zero(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
