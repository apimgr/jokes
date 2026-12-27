package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInitTemplates(t *testing.T) {
	Templates = nil

	if err := InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	if Templates == nil {
		t.Fatal("InitTemplates() left Templates nil")
	}
	if tpl := Templates.Lookup("content"); tpl == nil {
		t.Error("Templates missing expected \"content\" template from index.tmpl")
	}
	if tpl := Templates.Lookup("header"); tpl == nil {
		t.Error("Templates missing expected \"header\" template")
	}
}

func TestTemplateDictionaryFormatsValues(t *testing.T) {
	values, err := templateDictionary("count", 3, "page", "2")
	if err != nil {
		t.Fatalf("templateDictionary() error = %v", err)
	}
	if values["count"] != "3" || values["page"] != "2" {
		t.Fatalf("templateDictionary() = %#v", values)
	}
	if _, err := templateDictionary(3, "value"); err == nil {
		t.Fatal("templateDictionary() accepted a non-string key")
	}
	if _, err := templateDictionary("key"); err == nil {
		t.Fatal("templateDictionary() accepted an unmatched key")
	}
}

func TestTemplateRenderFailureUsesFixedEnglishErrorFallback(t *testing.T) {
	for _, test := range []struct {
		name, accept, contentType, bodyPart string
		language                            string
	}{
		{name: "html", accept: "text/html", contentType: "text/html; charset=utf-8", bodyPart: "<html lang=\"en\">"},
		{name: "html french stays fixed English", accept: "text/html", contentType: "text/html; charset=utf-8", bodyPart: "500 Internal Server Error", language: "fr"},
		{name: "json", accept: "application/json", contentType: "application/json; charset=utf-8", bodyPart: `"error":"SERVER_ERROR"`},
		{name: "json french stays fixed English", accept: "application/json", contentType: "application/json; charset=utf-8", bodyPart: `"message":"Internal Server Error"`, language: "fr"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/server/about", nil)
			if test.language != "" {
				request.Header.Set("Accept-Language", test.language)
			}
			request.Header.Set("Accept", test.accept)
			response := httptest.NewRecorder()
			context := &RequestContext{Writer: response, Request: request}
			context.HTML(http.StatusOK, "missing-template", nil)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("template failure status = %d, want 500", response.Code)
			}
			if got := response.Header().Get("Content-Type"); got != test.contentType {
				t.Errorf("template failure content type = %q, want %q", got, test.contentType)
			}
			if !strings.Contains(response.Body.String(), test.bodyPart) {
				t.Errorf("template failure body %q does not contain %q", response.Body.String(), test.bodyPart)
			}
			if strings.HasPrefix(test.name, "html") && !strings.Contains(response.Body.String(), ">Home</a>") {
				t.Errorf("template failure body is missing its fixed English home link: %q", response.Body.String())
			}
		})
	}
}
