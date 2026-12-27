package app

import (
	"reflect"
	"sort"
	"strings"

	"github.com/apimgr/jokes/src/config"
)

func changedConfigKeys(previous, next *config.ServerConfig) []string {
	if previous == nil || next == nil {
		return nil
	}
	var changed []string
	collectConfigChanges(reflect.ValueOf(previous), reflect.ValueOf(next), "", &changed)
	sort.Strings(changed)
	return changed
}

func collectConfigChanges(previous, next reflect.Value, prefix string, changed *[]string) {
	if !previous.IsValid() || !next.IsValid() {
		if previous.IsValid() != next.IsValid() && prefix != "" {
			*changed = append(*changed, prefix)
		}
		return
	}
	for previous.Kind() == reflect.Pointer || previous.Kind() == reflect.Interface {
		if previous.IsNil() {
			if next.IsNil() {
				return
			}
			if prefix != "" {
				*changed = append(*changed, prefix)
			}
			return
		}
		previous = previous.Elem()
	}
	for next.Kind() == reflect.Pointer || next.Kind() == reflect.Interface {
		if next.IsNil() {
			if prefix != "" {
				*changed = append(*changed, prefix)
			}
			return
		}
		next = next.Elem()
	}
	if previous.Type() != next.Type() {
		if prefix != "" {
			*changed = append(*changed, prefix)
		}
		return
	}
	switch previous.Kind() {
	case reflect.Struct:
		for index := 0; index < previous.NumField(); index++ {
			field := previous.Type().Field(index)
			if field.PkgPath != "" {
				continue
			}
			name := strings.Split(field.Tag.Get("yaml"), ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = field.Name
			}
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			collectConfigChanges(previous.Field(index), next.Field(index), path, changed)
		}
	case reflect.Map:
		keys := previous.MapKeys()
		seen := make(map[any]struct{}, len(keys))
		for _, key := range keys {
			seen[key.Interface()] = struct{}{}
		}
		for _, key := range next.MapKeys() {
			if _, exists := seen[key.Interface()]; !exists {
				keys = append(keys, key)
			}
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		for _, key := range keys {
			previousValue, nextValue := previous.MapIndex(key), next.MapIndex(key)
			path := prefix + "[" + key.String() + "]"
			collectConfigChanges(previousValue, nextValue, path, changed)
		}
	case reflect.Slice, reflect.Array:
		if !reflect.DeepEqual(previous.Interface(), next.Interface()) && prefix != "" {
			*changed = append(*changed, prefix)
		}
	default:
		if !reflect.DeepEqual(previous.Interface(), next.Interface()) && prefix != "" {
			*changed = append(*changed, prefix)
		}
	}
}
