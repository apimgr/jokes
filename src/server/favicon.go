package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/apimgr/jokes/src/common/urlutil"
	"github.com/apimgr/jokes/src/paths"
)

// embeddedFavicon is a minimal 1x1, 32-bit ICO image used when no custom
// favicon is configured.
var embeddedFavicon = []byte{
	0x00, 0x00, 0x01, 0x00, 0x01, 0x00,
	0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x20, 0x00,
	0x30, 0x00, 0x00, 0x00, 0x16, 0x00, 0x00, 0x00,
	0x28, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00,
	0x02, 0x00, 0x00, 0x00, 0x01, 0x00, 0x20, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x20, 0x40, 0xff, 0xff,
	0x00, 0x00, 0x00, 0x00,
}

var faviconState = struct {
	sync.Mutex
	source    string
	configDir string
	data      []byte
	mediaType string
	loadedAt  time.Time
}{mediaType: "image/x-icon"}

// SetFaviconSource configures a data URI, HTTPS URL, or file in assets/.
func SetFaviconSource(source, configDir string) {
	faviconState.Lock()
	faviconState.source = strings.TrimSpace(source)
	faviconState.configDir = configDir
	faviconState.data = nil
	faviconState.mediaType = ""
	faviconState.loadedAt = time.Time{}
	faviconState.Unlock()
}

// ServeFavicon sends the embedded default browser icon.
func ServeFavicon(w http.ResponseWriter, request *http.Request) {
	data, mediaType := currentFavicon()
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("ETag", etag)
	if request.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if request.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func currentFavicon() ([]byte, string) {
	faviconState.Lock()
	defer faviconState.Unlock()
	if faviconState.source == "" {
		return embeddedFavicon, "image/x-icon"
	}
	if faviconState.data != nil && time.Since(faviconState.loadedAt) < 24*time.Hour {
		return append([]byte(nil), faviconState.data...), faviconState.mediaType
	}
	source := faviconState.source
	var data []byte
	var mediaType string
	var err error
	switch {
	case strings.HasPrefix(strings.ToLower(source), "data:"):
		data, mediaType, err = decodeFaviconDataURI(source)
	case strings.HasPrefix(strings.ToLower(source), "https://"):
		cached, cachedType, cachedAt, cacheErr := readFaviconCache(faviconState.configDir)
		if cacheErr == nil && time.Since(cachedAt) < 24*time.Hour {
			faviconState.data, faviconState.mediaType, faviconState.loadedAt = cached, cachedType, cachedAt
			return append([]byte(nil), cached...), cachedType
		}
		client, clientErr := outbound.Client(&http.Client{Timeout: urlutil.DefaultFetchRemoteImageConfig().Timeout})
		if clientErr != nil {
			err = clientErr
		} else {
			data, mediaType, err = urlutil.FetchRemoteImageWithClient(context.Background(), source, urlutil.DefaultFetchRemoteImageConfig(), client)
		}
		if err != nil {
			if cacheErr == nil {
				faviconState.data, faviconState.mediaType, faviconState.loadedAt = cached, cachedType, time.Now()
				return append([]byte(nil), cached...), cachedType
			}
		}
		if err == nil {
			if cacheErr := writeFaviconCache(faviconState.configDir, data, mediaType); cacheErr != nil {
				log.Printf("WARN branding.favicon_cache_failed")
			}
		}
	default:
		data, mediaType, err = readLocalFavicon(source, faviconState.configDir)
	}
	if err != nil || len(data) == 0 {
		log.Printf("WARN branding.favicon_load_failed")
		faviconState.data, faviconState.mediaType, faviconState.loadedAt = embeddedFavicon, "image/x-icon", time.Now()
		return embeddedFavicon, "image/x-icon"
	}
	faviconState.data, faviconState.mediaType, faviconState.loadedAt = append([]byte(nil), data...), mediaType, time.Now()
	return data, mediaType
}

func readLocalFavicon(name, configDir string) ([]byte, string, error) {
	safeName, err := paths.SafeResourcePath(name)
	if err != nil || filepath.Base(safeName) != safeName || strings.ContainsAny(safeName, `/\\`) {
		return nil, "", fmt.Errorf("favicon must be an asset filename")
	}
	name = safeName
	extension := strings.ToLower(filepath.Ext(name))
	mediaTypes := map[string]string{".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon", ".webp": "image/webp", ".jpg": "image/jpeg", ".jpeg": "image/jpeg"}
	mediaType, ok := mediaTypes[extension]
	if !ok {
		return nil, "", fmt.Errorf("favicon format is not allowed")
	}
	path, err := paths.SafeFilePath(filepath.Join(configDir, "assets"), name)
	if err != nil {
		return nil, "", fmt.Errorf("favicon asset path is invalid")
	}
	directoryInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 || directoryInfo.Mode().Perm() != 0o700 {
		return nil, "", fmt.Errorf("favicon asset directory is unavailable")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() > 2*1024*1024 {
		return nil, "", fmt.Errorf("favicon asset is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", fmt.Errorf("open favicon asset")
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, "", fmt.Errorf("favicon asset changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, 2*1024*1024+1))
	if err != nil || len(data) == 0 || len(data) > 2*1024*1024 {
		return nil, "", fmt.Errorf("read favicon asset")
	}
	return data, mediaType, nil
}

func decodeFaviconDataURI(value string) ([]byte, string, error) {
	comma := strings.IndexByte(value, ',')
	if comma < 0 {
		return nil, "", fmt.Errorf("invalid favicon data URI")
	}
	metadata, payload := value[5:comma], value[comma+1:]
	mediaType := strings.TrimSuffix(metadata, ";base64")
	if mediaType != "image/png" && mediaType != "image/jpeg" && mediaType != "image/webp" && mediaType != "image/x-icon" && mediaType != "image/svg+xml" {
		return nil, "", fmt.Errorf("favicon data URI type is not allowed")
	}
	var data []byte
	var err error
	if strings.HasSuffix(metadata, ";base64") {
		data, err = base64.StdEncoding.DecodeString(payload)
	} else {
		var decoded string
		decoded, err = url.PathUnescape(payload)
		data = []byte(decoded)
	}
	if err != nil || len(data) == 0 || len(data) > 256*1024 {
		return nil, "", fmt.Errorf("favicon data URI is invalid or too large")
	}
	return data, mediaType, nil
}

func writeFaviconCache(configDir string, data []byte, mediaType string) error {
	directory := filepath.Join(configDir, "cache", "branding")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create branding cache")
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return fmt.Errorf("secure branding cache directory")
	}
	cachePath := filepath.Join(directory, "favicon")
	if err := os.WriteFile(cachePath, data, 0o600); err != nil {
		return fmt.Errorf("write branding cache")
	}
	if err := os.Chmod(cachePath, 0o600); err != nil {
		return fmt.Errorf("secure branding cache")
	}
	metadata, _ := json.Marshal(struct {
		MediaType string    `json:"media_type"`
		FetchedAt time.Time `json:"fetched_at"`
	}{MediaType: mediaType, FetchedAt: time.Now().UTC()})
	metadataPath := filepath.Join(directory, "favicon.json")
	if err := os.WriteFile(metadataPath, metadata, 0o600); err != nil {
		return fmt.Errorf("write branding cache metadata")
	}
	if err := os.Chmod(metadataPath, 0o600); err != nil {
		return fmt.Errorf("secure branding cache metadata")
	}
	return nil
}

func readFaviconCache(configDir string) ([]byte, string, time.Time, error) {
	directory := filepath.Join(configDir, "cache", "branding")
	path := filepath.Join(directory, "favicon")
	directoryInfo, err := os.Lstat(directory)
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 || directoryInfo.Mode().Perm() != 0o700 {
		return nil, "", time.Time{}, fmt.Errorf("inspect branding cache directory")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > 10*1024*1024 {
		return nil, "", time.Time{}, fmt.Errorf("read branding cache")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("open branding cache")
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, "", time.Time{}, fmt.Errorf("branding cache changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, 10*1024*1024+1))
	if err != nil || len(data) == 0 || len(data) > 10*1024*1024 {
		return nil, "", time.Time{}, fmt.Errorf("read branding cache")
	}
	metadataPath := filepath.Join(directory, "favicon.json")
	metadataInfo, err := os.Lstat(metadataPath)
	if err != nil || !metadataInfo.Mode().IsRegular() || metadataInfo.Mode()&os.ModeSymlink != 0 || metadataInfo.Mode().Perm() != 0o600 || metadataInfo.Size() > 4096 {
		return nil, "", time.Time{}, fmt.Errorf("inspect branding metadata")
	}
	metadata, err := os.ReadFile(filepath.Join(directory, "favicon.json"))
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("read branding metadata")
	}
	var value struct {
		MediaType string `json:"media_type"`
	}
	if json.Unmarshal(metadata, &value) != nil {
		return nil, "", time.Time{}, fmt.Errorf("decode branding metadata")
	}
	if _, _, err := mime.ParseMediaType(value.MediaType); err != nil {
		return nil, "", time.Time{}, err
	}
	return data, value.MediaType, info.ModTime(), nil
}
