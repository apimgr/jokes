package server

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func readBrandingAsset(directory, name string) ([]byte, os.FileInfo, error) {
	if filepath.Base(name) != name || !allowedBrandAsset(name) {
		return nil, nil, errors.New("branding asset name is invalid")
	}
	root, err := os.Lstat(directory)
	if err != nil || !root.IsDir() || root.Mode()&os.ModeSymlink != 0 || root.Mode().Perm() != 0o700 {
		return nil, nil, errors.New("branding asset directory is unavailable")
	}
	path := filepath.Join(directory, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > brandingImageLimit {
		return nil, nil, errors.New("branding asset is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, errors.New("open branding asset")
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, nil, errors.New("branding asset changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, brandingImageLimit+1))
	if err != nil || len(data) == 0 || len(data) > brandingImageLimit {
		return nil, nil, errors.New("read branding asset")
	}
	if strings.EqualFold(filepath.Ext(name), ".svg") && !validBrandingSVG(data) {
		return nil, nil, errors.New("branding SVG contains invalid content")
	}
	return data, info, nil
}

func validBrandingSVG(data []byte) bool {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	rootSeen := false
	rootClosed := false
	depth := 0
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return rootSeen && rootClosed
		}
		if err != nil {
			return false
		}
		switch value := token.(type) {
		case xml.Directive:
			return false
		case xml.StartElement:
			if !rootSeen {
				if !strings.EqualFold(value.Name.Local, "svg") {
					return false
				}
				rootSeen = true
			} else if rootClosed || strings.EqualFold(value.Name.Local, "script") || strings.EqualFold(value.Name.Local, "foreignObject") {
				return false
			}
			depth++
			for _, attribute := range value.Attr {
				name := strings.ToLower(attribute.Name.Local)
				if strings.HasPrefix(name, "on") || (name == "href" && !strings.HasPrefix(strings.TrimSpace(attribute.Value), "#")) {
					return false
				}
			}
		case xml.EndElement:
			depth--
			if rootSeen && depth == 0 && strings.EqualFold(value.Name.Local, "svg") {
				rootClosed = true
			}
		}
	}
}
