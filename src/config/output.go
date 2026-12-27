package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/apimgr/jokes/src/common/boolparse"
	"gopkg.in/yaml.v3"
)

// OutputConfig controls terminal color and emoji behavior.
type OutputConfig struct {
	Color          bool `yaml:"-"`
	ColorSet       bool `yaml:"-"`
	ColorSpecified bool `yaml:"-"`
	Emoji          bool `yaml:"-"`
	EmojiSet       bool `yaml:"-"`
}

// UnmarshalYAML accepts the documented color and optional emoji settings.
func (settings *OutputConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("output settings must be a mapping")
	}
	var candidate OutputConfig
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index].Value, node.Content[index+1]
		switch key {
		case "color":
			if value.Kind != yaml.ScalarNode {
				return fmt.Errorf("output.color must be auto or a supported truthy/falsey value")
			}
			if err := candidate.SetColor(value.Value); err != nil {
				return err
			}
		case "emoji":
			if value.Kind != yaml.ScalarNode {
				return fmt.Errorf("output.emoji must be a supported truthy/falsey value")
			}
			if err := candidate.SetEmoji(value.Value); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown output setting %q", key)
		}
	}
	*settings = candidate
	return nil
}

// MarshalYAML preserves only explicitly configured output choices.
func (settings OutputConfig) MarshalYAML() (any, error) {
	values := make(map[string]any, 2)
	if settings.ColorSpecified {
		if settings.Color {
			values["color"] = "yes"
		} else if settings.ColorSet {
			values["color"] = "no"
		} else {
			values["color"] = "auto"
		}
	}
	if settings.EmojiSet {
		values["emoji"] = settings.Emoji
	}
	return values, nil
}

// SetEmoji applies an explicit truthy or falsey emoji mode.
func (settings *OutputConfig) SetEmoji(mode string) error {
	value, err := boolparse.Parse(mode, false)
	if err != nil {
		return fmt.Errorf("output.emoji must be a supported truthy/falsey value")
	}
	settings.Emoji = value
	settings.EmojiSet = true
	return nil
}

// SetColor applies an explicit color mode; auto leaves detection to the runtime.
func (settings *OutputConfig) SetColor(mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return fmt.Errorf("output.color must be auto or a supported truthy/falsey value")
	}
	if mode == "auto" {
		settings.Color = false
		settings.ColorSet = false
		settings.ColorSpecified = true
	}
	if mode != "auto" {
		value, err := boolparse.Parse(mode, false)
		if err != nil {
			return fmt.Errorf("output.color must be auto or a supported truthy/falsey value")
		}
		settings.Color = value
		settings.ColorSet = true
		settings.ColorSpecified = true
	}
	return nil
}

func mergeOutputConfigFile(path string, current *OutputConfig) error {
	data, err := readConfigFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var document struct {
		Output *OutputConfig `yaml:"output"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	if document.Output == nil {
		return nil
	}
	if document.Output.ColorSpecified {
		current.Color, current.ColorSet, current.ColorSpecified = document.Output.Color, document.Output.ColorSet, true
	}
	if document.Output.EmojiSet {
		current.Emoji, current.EmojiSet = document.Output.Emoji, true
	}
	return nil
}
