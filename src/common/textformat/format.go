package textformat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Response formats a legacy response value as its plain-text representation.
func Response(body []byte) string {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return string(body)
	}
	value := envelope["value"]
	if value == nil {
		value = envelope["data"]
	}
	if value == nil {
		value = envelope["message"]
	}
	return formatTextValue(value)
}

// Serialize formats a canonical API response using the route's text contract.
func Serialize(body []byte, path, primary, message string) string {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoded, err := decodeOrderedJSON(decoder)
	envelope, ok := decoded.(orderedObject)
	if err != nil || !ok {
		return string(body)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return string(body)
	}
	if ok, present := envelope.values["ok"].(bool); present && !ok {
		code, _ := envelope.values["error"].(string)
		failureMessage, _ := envelope.values["message"].(string)
		if code == "" {
			code = "ERROR"
		}
		return "ERROR: " + code + ": " + failureMessage + "\n"
	}
	value, exists := envelope.values["data"]
	if !exists {
		value, exists = envelope.values["value"]
	}
	healthRoute := strings.HasSuffix(strings.TrimSuffix(path, ".txt"), "/server/healthz") || strings.TrimSuffix(path, ".txt") == "/api/healthz"
	if !exists && healthRoute {
		value = envelope
	}
	if envelopeMessage, ok := envelope.values["message"].(string); ok && envelopeMessage != "" {
		message = envelopeMessage
	}
	if primary != "" {
		if object, ok := objectValues(value); ok {
			if primaryValue, found := object[primary]; found && primaryValue != nil {
				return formatTextValue(primaryValue)
			}
			if setup, found := object["setup"].(string); found {
				delivery, _ := object["delivery"].(string)
				return setup + "\n" + delivery + "\n"
			}
		}
	}
	if healthRoute {
		return strings.Join(textFields(value, ""), "\n") + "\n"
	}
	if value == nil {
		if message == "" {
			message = "OK"
		}
		return "OK: " + message + "\n"
	}
	if object, ok := objectValues(value); ok {
		if joke, found := object["joke"].(string); found && primary == "" {
			return joke + "\n"
		}
		if message == "" {
			message = "OK"
		}
		return "OK: " + message + "\n" + strings.Join(textFields(value, ""), "\n") + "\n"
	}
	if values, ok := value.([]any); ok {
		return formatTextList(values)
	}
	return formatTextValue(value)
}

func formatTextList(values []any) string {
	message := fmt.Sprintf("%d items found", len(values))
	var output strings.Builder
	output.WriteString("OK: " + message + "\n")
	for index, value := range values {
		if index > 0 {
			output.WriteByte('\n')
		}
		if _, ok := objectValues(value); ok {
			output.WriteString(strings.Join(textFields(value, ""), "\n"))
		} else {
			output.WriteString(strings.TrimSuffix(formatTextValue(value), "\n"))
		}
		output.WriteByte('\n')
	}
	return output.String()
}

type orderedObject struct {
	keys   []string
	values map[string]any
}

func objectValues(value any) (map[string]any, bool) {
	switch object := value.(type) {
	case orderedObject:
		return object.values, true
	case map[string]any:
		return object, true
	default:
		return nil, false
	}
}

func decodeOrderedJSON(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := orderedObject{keys: make([]string, 0), values: make(map[string]any)}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("JSON object key is not a string")
			}
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			object.keys = append(object.keys, key)
			object.values[key] = value
		}
		_, err := decoder.Token()
		return object, err
	case '[':
		values := make([]any, 0)
		for decoder.More() {
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		_, err := decoder.Token()
		return values, err
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func textFields(value any, prefix string) []string {
	values, valid := objectValues(value)
	if !valid {
		return nil
	}
	var keys []string
	if object, ok := value.(orderedObject); ok {
		keys = object.keys
	} else {
		keys = make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
	}
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		name := key
		if prefix != "" {
			name = prefix + "." + key
		}
		switch nested := value.(type) {
		case orderedObject, map[string]any:
			lines = append(lines, textFields(nested, name)...)
		case []any:
			if scalarList(nested) {
				parts := make([]string, 0, len(nested))
				for _, item := range nested {
					parts = append(parts, fmt.Sprint(item))
				}
				lines = append(lines, name+": "+strings.Join(parts, ", "))
			} else {
				for _, child := range nested {
					if _, ok := objectValues(child); ok {
						lines = append(lines, textFields(child, name)...)
					}
				}
			}
		default:
			lines = append(lines, name+": "+fmt.Sprint(value))
		}
	}
	return lines
}

func scalarList(values []any) bool {
	for _, value := range values {
		switch value.(type) {
		case orderedObject, map[string]any, []any:
			return false
		}
	}
	return true
}

func formatTextValue(value any) string {
	switch result := value.(type) {
	case string:
		return result + "\n"
	case []any:
		lines := make([]string, 0, len(result))
		for _, item := range result {
			lines = append(lines, strings.TrimSuffix(formatTextValue(item), "\n"))
		}
		return strings.Join(lines, "\n") + "\n"
	case map[string]any:
		if jokes, ok := result["jokes"].([]any); ok {
			return formatTextValue(jokes)
		}
		if setup, ok := result["setup"].(string); ok {
			delivery, _ := result["delivery"].(string)
			return setup + "\n" + delivery + "\n"
		}
		if joke, ok := result["joke"].(string); ok {
			return joke + "\n"
		}
		encoded, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return fmt.Sprint(value) + "\n"
		}
		return string(encoded) + "\n"
	default:
		return fmt.Sprint(value) + "\n"
	}
}
