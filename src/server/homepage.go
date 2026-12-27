package server

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/i18n"
	models "github.com/apimgr/jokes/src/server/model"
)

var homepageIDPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type HomepageData struct {
	Title         string            `json:"title"`
	Description   string            `json:"description"`
	Badge         *HomepageBadge    `json:"badge"`
	LeadComponent *string           `json:"lead_component"`
	Actions       []HomepageAction  `json:"actions"`
	Stats         []HomepageStat    `json:"stats"`
	Sections      []HomepageSection `json:"sections"`
}

type HomepageBadge struct {
	Label  string `json:"label"`
	Status string `json:"status"`
}

type HomepageAction struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	URL     string `json:"url"`
	Primary bool   `json:"primary"`
}

type HomepageStat struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Value string `json:"value"`
}

type HomepageSection struct {
	ID          string            `json:"id"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Items       []HomepageItem    `json:"items"`
	Commands    []HomepageCommand `json:"commands"`
	Component   string            `json:"component,omitempty"`
}

type HomepageItem struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	URL         *string `json:"url"`
	Description string  `json:"description"`
}

type HomepageCommand struct {
	ID      string `json:"id"`
	Lang    string `json:"lang"`
	Command string `json:"command"`
}

func homepageData(request *http.Request) (HomepageData, error) {
	language := requestLanguage(request)
	count := func(value int) string { return commonformat.Count(int64(value), language) }
	data := HomepageData{
		Title:       i18n.TranslateFormat(language, "homepage.title", map[string]string{"project_name": "Jokes"}),
		Description: i18n.T(language, "homepage.description"),
		Actions: []HomepageAction{
			{ID: "browse", Label: i18n.T(language, "homepage.actions.browse.label"), URL: "/browse", Primary: true},
			{ID: "api-reference", Label: i18n.T(language, "homepage.actions.api-reference.label"), URL: "/server/docs/swagger"},
		},
		Stats: []HomepageStat{
			{ID: "total-jokes", Label: i18n.T(language, "homepage.stats.total-jokes.label"), Value: i18n.TranslateFormat(language, "homepage.stats.total-jokes.value", map[string]string{"count": count(models.GetJokesCount())})},
			{ID: "categories", Label: i18n.T(language, "homepage.stats.categories.label"), Value: i18n.TranslateFormat(language, "homepage.stats.categories.value", map[string]string{"count": count(len(models.GetCategories()))})},
		},
		Sections: []HomepageSection{},
	}
	for index := range data.Sections {
		if data.Sections[index].Items == nil {
			data.Sections[index].Items = []HomepageItem{}
		}
		if data.Sections[index].Commands == nil {
			data.Sections[index].Commands = []HomepageCommand{}
		}
	}
	if err := validateHomepageData(data); err != nil {
		return HomepageData{}, err
	}
	return data, nil
}

func validateHomepageData(data HomepageData) error {
	if strings.TrimSpace(data.Title) == "" || strings.TrimSpace(data.Description) == "" {
		return errors.New("homepage title and description are required")
	}
	if data.Badge != nil && (strings.TrimSpace(data.Badge.Label) == "" || !map[string]bool{"ok": true, "info": true, "warning": true, "neutral": true}[data.Badge.Status]) {
		return errors.New("homepage badge is invalid")
	}
	if len(data.Actions) > 2 {
		return errors.New("homepage supports at most two actions")
	}
	seenActions := make(map[string]struct{}, len(data.Actions))
	seenSections := make(map[string]struct{}, len(data.Sections))
	for index, action := range data.Actions {
		if !homepageIDPattern.MatchString(action.ID) || !validHomepageURL(action.URL) || strings.TrimSpace(action.Label) == "" {
			return errors.New("homepage action is invalid")
		}
		if action.Primary && index != 0 {
			return errors.New("only the first homepage action may be primary")
		}
		if _, exists := seenActions[action.ID]; exists {
			return errors.New("homepage action ids must be unique")
		}
		seenActions[action.ID] = struct{}{}
	}
	seenStats := make(map[string]struct{}, len(data.Stats))
	for _, stat := range data.Stats {
		if !homepageIDPattern.MatchString(stat.ID) || strings.TrimSpace(stat.Label) == "" || strings.TrimSpace(stat.Value) == "" {
			return errors.New("homepage stat is invalid")
		}
		if _, exists := seenStats[stat.ID]; exists {
			return errors.New("homepage stat ids must be unique")
		}
		seenStats[stat.ID] = struct{}{}
	}
	for _, section := range data.Sections {
		if !homepageIDPattern.MatchString(section.ID) {
			return errors.New("homepage section id is invalid")
		}
		if _, exists := seenSections[section.ID]; exists {
			return errors.New("homepage section ids must be unique")
		}
		seenSections[section.ID] = struct{}{}
		kinds := 0
		if len(section.Items) != 0 {
			kinds++
			if strings.TrimSpace(section.Title) == "" {
				return errors.New("homepage item sections require a title")
			}
		}
		if len(section.Commands) != 0 {
			kinds++
			if strings.TrimSpace(section.Title) == "" {
				return errors.New("homepage command sections require a title")
			}
		}
		if section.Component != "" {
			kinds++
			if strings.TrimSpace(section.Title) == "" && strings.TrimSpace(section.Description) != "" {
				return errors.New("untitled homepage components cannot have a description")
			}
		}
		if kinds != 1 {
			return errors.New("homepage sections require exactly one content type")
		}
		seenItems := make(map[string]struct{}, len(section.Items))
		for _, item := range section.Items {
			if !homepageIDPattern.MatchString(item.ID) || strings.TrimSpace(item.Label) == "" || strings.TrimSpace(item.Description) == "" || (item.URL != nil && !validHomepageURL(*item.URL)) {
				return errors.New("homepage item is invalid")
			}
			if _, exists := seenItems[item.ID]; exists {
				return errors.New("homepage item ids must be unique within a section")
			}
			seenItems[item.ID] = struct{}{}
		}
		seenCommands := make(map[string]struct{}, len(section.Commands))
		for _, command := range section.Commands {
			if !homepageIDPattern.MatchString(command.ID) || strings.TrimSpace(command.Lang) == "" || strings.TrimSpace(command.Command) == "" {
				return errors.New("homepage command is invalid")
			}
			if _, exists := seenCommands[command.ID]; exists {
				return errors.New("homepage command ids must be unique within a section")
			}
			seenCommands[command.ID] = struct{}{}
		}
	}
	return nil
}

func validHomepageURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.IsAbs() {
		return parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil
	}
	return strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") && parsed.Host == ""
}

func ServeHomepageJSON(c *RequestContext) {
	data, err := homepageData(c.Request)
	if err != nil {
		c.JSON(http.StatusInternalServerError, map[string]any{"ok": false, "error": "INTERNAL_ERROR", "message": "Homepage data is unavailable"})
		return
	}
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": data})
}
