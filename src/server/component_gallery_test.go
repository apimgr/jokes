package server

import (
	"testing"

	"github.com/apimgr/jokes/src/common/i18n"
)

func TestComponentGalleryIncludesCatalogMatrix(t *testing.T) {
	components := componentGalleryComponents("en")
	byName := make(map[string]componentGalleryComponent, len(components))
	for _, component := range components {
		byName[component.Name] = component
	}
	for _, name := range []string{"Button", "Input", "Form group", "Toggle", "Check and radio", "Tile", "Badge", "Alert", "Toast", "Modal and popover", "Table", "Navigation", "Link", "Header and footer", "Hub list", "Info list", "Empty state", "Site banner", "Icon", "Page heading", "Joke display", "Joke list", "Landing hero", "Feature cards", "Statistics", "Health status", "Health feature list", "Token record", "Contact form", "Privacy content", "Code and copy", "Message and error", "Tooltip", "PWA install notice", "Cookie banner", "Navigation drawer", "Status", "Stats and lists", "Admin shell", "Theme toggle", "Skip link"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("component gallery does not include %q", name)
		}
	}
	assertCase := func(componentName, variant, size, state string) {
		t.Helper()
		for _, galleryCase := range byName[componentName].Cases {
			if galleryCase.Variant == variant && galleryCase.Size == size && galleryCase.State == state {
				return
			}
		}
		t.Errorf("component gallery omits %s variant=%s size=%s state=%s", componentName, variant, size, state)
	}
	for _, size := range []string{"default", "sm", "lg", "xl"} {
		for _, state := range []string{"default", "hover", "active", "focus", "disabled", "loading", "pressed"} {
			assertCase("Button", "primary", size, state)
		}
	}
	for _, state := range []string{"default", "hover", "focus", "invalid", "disabled", "read-only"} {
		assertCase("Input", "default", "default", state)
	}
	for _, state := range []string{"empty", "one-row", "many-rows", "sorted"} {
		assertCase("Table", "default", "default", state)
	}
	for _, state := range []string{"open", "closing", "focus trapped", "backdrop", "popover-open"} {
		assertCase("Modal and popover", "default", "default", state)
	}
	assertCase("Page heading", "default", "default", "default")
}

func TestComponentGalleryFramesCoverThemesAndDirections(t *testing.T) {
	frames := componentGalleryFrames("en")
	if len(frames) != 4 {
		t.Fatalf("component gallery has %d theme/direction frames, want 4", len(frames))
	}
	seen := make(map[string]bool, len(frames))
	for _, frame := range frames {
		seen[frame.Theme+"/"+frame.Direction] = len(frame.Components) > 0
	}
	for _, key := range []string{"dark/ltr", "dark/rtl", "light/ltr", "light/rtl"} {
		if !seen[key] {
			t.Errorf("component gallery does not render %s", key)
		}
	}
}

func TestComponentGalleryTranslationsExistForRegisteredLanguages(t *testing.T) {
	keys := []string{
		"component_gallery.title", "component_gallery.lead", "component_gallery.frame",
		"component_gallery.component_states", "component_gallery.case_label", "component_gallery.button_label",
		"component_gallery.components.button", "component_gallery.components.navigation_drawer", "component_gallery.components.page_heading",
		"component_gallery.values.default", "component_gallery.values.focus_trapped", "component_gallery.values.available",
		"component_gallery.labels.action", "component_gallery.labels.invalid_email", "component_gallery.labels.dialog_body",
		"component_gallery.labels.popover_body",
		"component_gallery.labels.operations_workspace",
	}
	for _, language := range i18n.SupportedLanguages() {
		for _, key := range keys {
			if !i18n.HasTranslation(language.Code, key) {
				t.Errorf("language %s is missing gallery translation %s", language.Code, key)
			}
		}
	}
}
