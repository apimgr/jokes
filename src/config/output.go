package config

import (
	"fmt"
	"os"
	"strings"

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

// UnmarshalYAML accepts the documented output.color enum and optional emoji override.
func (settings *OutputConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("output settings must be a mapping")
	}
	var candidate OutputConfig
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index].Value, node.Content[index+1]
		switch key {
		case "color":
			var mode string
			if err := value.Decode(&mode); err != nil {
				return fmt.Errorf("output.color must be auto, yes, or no: %w", err)
			}
			if err := candidate.SetColor(mode); err != nil {
				return err
			}
		case "emoji":
			if err := value.Decode(&candidate.Emoji); err != nil {
				return fmt.Errorf("output.emoji must be a boolean: %w", err)
			}
			candidate.EmojiSet = true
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

// SetColor applies an explicit color mode; auto leaves detection to the runtime.
func (settings *OutputConfig) SetColor(mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "auto":
		settings.Color = false
		settings.ColorSet = false
		settings.ColorSpecified = true
	case "yes":
		settings.Color = true
		settings.ColorSet = true
		settings.ColorSpecified = true
	case "no":
		settings.Color = false
		settings.ColorSet = true
		settings.ColorSpecified = true
	default:
		return fmt.Errorf("output.color must be auto, yes, or no")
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
