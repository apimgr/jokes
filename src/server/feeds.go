package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
)

type atomFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	Title   string      `xml:"title"`
	ID      string      `xml:"id"`
	Updated string      `xml:"updated"`
	Links   []atomLink  `xml:"link"`
	Entries []atomEntry `xml:"entry,omitempty"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
}

type atomEntry struct {
	ID        string   `xml:"id"`
	Title     string   `xml:"title"`
	Link      atomLink `xml:"link"`
	Published string   `xml:"published"`
	Updated   string   `xml:"updated"`
	Summary   string   `xml:"summary"`
}

type rssFeed struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string    `xml:"title"`
	Link          string    `xml:"link"`
	Description   string    `xml:"description"`
	LastBuildDate string    `xml:"lastBuildDate,omitempty"`
	Items         []rssItem `xml:"item,omitempty"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	PubDate     string `xml:"pubDate"`
	Description string `xml:"description"`
}

// ServeAtomFeed emits an Atom feed. The embedded joke corpus has no creation
// timestamps, so it correctly contributes no entries.
func ServeAtomFeed(w http.ResponseWriter, request *http.Request) {
	serveFeed(w, request, true)
}

// ServeRSSFeed emits an RSS feed. The embedded joke corpus has no creation
// timestamps, so it correctly contributes no entries.
func ServeRSSFeed(w http.ResponseWriter, request *http.Request) {
	serveFeed(w, request, false)
}

func serveFeed(w http.ResponseWriter, request *http.Request, atom bool) {
	now := time.Now().UTC().Truncate(time.Minute)
	seo, brand := snapshotSEOConfig()
	title := seo.Feed.Title
	if title == "" {
		title = brand.Title
	}
	if title == "" {
		title = "Jokes API"
	}
	description := brand.Description
	if description == "" {
		description = "Curated jokes for web, API, and CLI."
	}
	baseURL := BuildURL(request, "/")
	feedURL := BuildURL(request, "/feed.xml")
	contentType := "application/atom+xml; charset=utf-8"
	var document []byte
	var err error
	if atom {
		feed := atomFeed{Title: title, ID: baseURL, Updated: now.Format(time.RFC3339), Links: []atomLink{{Href: feedURL, Rel: "self"}, {Href: baseURL, Rel: "alternate"}}, Entries: []atomEntry{}}
		document, err = xml.Marshal(feed)
	} else {
		contentType = "application/rss+xml; charset=utf-8"
		feed := rssFeed{Version: "2.0", Channel: rssChannel{Title: title, Link: baseURL, Description: description, Items: []rssItem{}}}
		document, err = xml.Marshal(feed)
	}
	if err != nil {
		language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
		http.Error(w, i18n.T(language, "errors.internal"), http.StatusInternalServerError)
		return
	}
	document = append([]byte(xml.Header), document...)
	hash := sha256.Sum256(document)
	etag := `"` + hex.EncodeToString(hash[:]) + `"`
	lastModified := now.Format(http.TimeFormat)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", lastModified)
	if strings.TrimSpace(request.Header.Get("If-None-Match")) == etag || (request.Header.Get("If-None-Match") == "" && modifiedSince(request.Header.Get("If-Modified-Since"), now)) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if request.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(document)
}

func modifiedSince(value string, modified time.Time) bool {
	if value == "" {
		return false
	}
	parsed, err := http.ParseTime(value)
	return err == nil && !modified.Truncate(time.Second).After(parsed)
}
