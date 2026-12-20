package server

import (
	"net/http"
	"strings"

	"github.com/apimgr/jokes/src/common/i18n"
)

type componentGalleryData struct {
	PageData
	Frames []componentGalleryFrame
}

type componentGalleryFrame struct {
	Theme         string
	ThemeText     string
	Direction     string
	DirectionText string
	Components    []componentGalleryComponent
}

type componentGalleryComponent struct {
	Name     string
	NameText string
	Cases    []componentGalleryCase
}

type componentGalleryCase struct {
	Variant     string
	Size        string
	State       string
	ID          string
	VariantText string
	SizeText    string
	StateText   string
}

type componentGallerySpec struct {
	name     string
	variants []string
	sizes    []string
	states   []string
}

// ServeComponentGallery renders the shared and project component state matrix.
// The route must be mounted behind the debug flag and operator-token middleware.
func ServeComponentGallery(c *RequestContext) {
	page := commonPageData(c, "", "", "components")
	page.Title = i18n.T(page.Language, "component_gallery.title")
	page.Description = i18n.T(page.Language, "component_gallery.lead")
	page.SEO = pageSEO(page.Title, page.Description, RequestOrigin(c)+c.Request.URL.Path, "components")
	page.CanonicalURL = page.SEO.CanonicalURL
	frames := componentGalleryFrames(page.Language)
	c.HTML(http.StatusOK, "base.tmpl", componentGalleryData{PageData: page, Frames: frames})
}

func componentGalleryFrames(language string) []componentGalleryFrame {
	frames := make([]componentGalleryFrame, 0, 4)
	for _, theme := range []string{"dark", "light"} {
		for _, direction := range []string{"ltr", "rtl"} {
			frames = append(frames, componentGalleryFrame{
				Theme: theme, ThemeText: i18n.T(language, "component_gallery.values."+theme),
				Direction: direction, DirectionText: i18n.T(language, "component_gallery.values."+galleryTranslationKey(direction)),
				Components: componentGalleryComponents(language),
			})
		}
	}
	return frames
}

func componentGalleryComponents(language string) []componentGalleryComponent {
	specs := []componentGallerySpec{
		{name: "Button", variants: []string{"primary", "secondary", "danger", "ghost", "icon", "block"}, sizes: []string{"default", "sm", "lg", "xl"}, states: []string{"default", "hover", "active", "focus", "disabled", "loading", "pressed"}},
		{name: "Input", sizes: []string{"default", "sm", "lg"}, states: []string{"default", "hover", "focus", "invalid", "disabled", "read-only"}},
		{name: "Form group", variants: []string{"default", "error", "success"}, states: []string{"default", "invalid"}},
		{name: "Toggle", sizes: []string{"default", "sm", "lg"}, states: []string{"off", "on", "focus", "off-disabled", "on-disabled"}},
		{name: "Check and radio", states: []string{"off", "on", "focus", "off-disabled", "on-disabled", "indeterminate"}},
		{name: "Tile", sizes: []string{"default", "sm", "lg", "xl"}, states: []string{"default", "hover", "selected", "focus", "disabled"}},
		{name: "Badge", variants: []string{"ok", "warning", "error", "info", "neutral", "production", "development", "debug"}, sizes: []string{"default", "sm", "lg"}, states: []string{"default"}},
		{name: "Alert", variants: []string{"info", "success", "warning", "error"}, states: []string{"default"}},
		{name: "Toast", variants: []string{"success", "info", "warning", "error"}, states: []string{"default", "removing"}},
		{name: "Modal and popover", states: []string{"open", "closing", "focus trapped", "backdrop", "popover-open"}},
		{name: "Table", sizes: []string{"default", "sm"}, states: []string{"empty", "one-row", "many-rows", "sorted"}},
		{name: "Navigation", states: []string{"default", "hover", "focus", "current", "expanded"}},
		{name: "Link", states: []string{"default", "hover", "focus", "current"}},
		{name: "Header and footer", states: []string{"default"}},
		{name: "Hub list", states: []string{"default", "hover", "focus"}},
		{name: "Info list", states: []string{"default"}},
		{name: "Empty state", sizes: []string{"default", "lg", "xl"}, states: []string{"default"}},
		{name: "Site banner", variants: []string{"info", "warning", "error", "success"}, states: []string{"default"}},
		{name: "Icon", sizes: []string{"default", "sm", "lg", "xl"}, states: []string{"default"}},
		{name: "Page heading", states: []string{"default"}},
		{name: "Joke display", states: []string{"single", "two-part", "long-text", "categorized"}},
		{name: "Joke list", states: []string{"default", "empty"}},
		{name: "Landing hero", states: []string{"default"}},
		{name: "Feature cards", states: []string{"default"}},
		{name: "Statistics", states: []string{"zero", "populated"}},
		{name: "Health status", variants: []string{"ok", "warning", "error", "disabled"}, states: []string{"default"}},
		{name: "Health feature list", states: []string{"enabled", "disabled"}},
		{name: "Token record", variants: []string{"primary", "linked"}, states: []string{"masked", "revealed", "revoked"}},
		{name: "Contact form", variants: []string{"contact", "security report"}, states: []string{"default", "validation error", "review"}},
		{name: "Privacy content", states: []string{"default", "consent required"}},
		{name: "Code and copy", states: []string{"default", "copy feedback"}},
		{name: "Message and error", variants: []string{"success", "info", "warning", "error"}, states: []string{"success", "loading", "not found", "unavailable"}},
		{name: "Tooltip", states: []string{"hidden", "revealed"}},
		{name: "PWA install notice", variants: []string{"available", "hidden"}, states: []string{"online", "offline"}},
		{name: "Cookie banner", states: []string{"default"}},
		{name: "Navigation drawer", states: []string{"closed", "open", "focus"}},
		{name: "Status", variants: []string{"ok", "info", "warning", "error", "neutral"}, states: []string{"default", "loading"}},
		{name: "Stats and lists", states: []string{"default", "empty", "enabled", "disabled"}},
		{name: "Admin shell", states: []string{"default"}},
		{name: "Theme toggle", states: []string{"default", "focus"}},
		{name: "Skip link", states: []string{"default", "focus"}},
	}
	components := make([]componentGalleryComponent, 0, len(specs))
	for _, spec := range specs {
		variants := spec.variants
		if len(variants) == 0 {
			variants = []string{"default"}
		}
		sizes := spec.sizes
		if len(sizes) == 0 {
			sizes = []string{"default"}
		}
		component := componentGalleryComponent{Name: spec.name, NameText: i18n.T(language, "component_gallery.components."+galleryTranslationKey(spec.name))}
		for _, variant := range variants {
			for _, size := range sizes {
				for _, state := range spec.states {
					id := strings.NewReplacer(" ", "-", "/", "-", "+", "-").Replace(strings.Join([]string{variant, size, state}, "-"))
					component.Cases = append(component.Cases, componentGalleryCase{
						Variant: variant, Size: size, State: state, ID: id,
						VariantText: i18n.T(language, "component_gallery.values."+galleryTranslationKey(variant)),
						SizeText:    i18n.T(language, "component_gallery.values."+galleryTranslationKey(size)),
						StateText:   i18n.T(language, "component_gallery.values."+galleryTranslationKey(state)),
					})
				}
			}
		}
		components = append(components, component)
	}
	return components
}

func galleryTranslationKey(value string) string {
	return strings.NewReplacer(" ", "_", "-", "_", "+", "_", "/", "_").Replace(strings.ToLower(value))
}
