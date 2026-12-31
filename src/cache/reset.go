package cache

import (
	"context"
	"strings"
)

// ResetApplicationKeys deletes only keys that use this application's configured prefix.
func (c *RedisCounter) ResetApplicationKeys(ctx context.Context) error {
	if c == nil || c.client == nil {
		return nil
	}
	prefix := escapeRedisGlob(c.prefix)
	pattern := prefix + "*"
	var cursor uint64
	for {
		keys, next, err := c.client.Scan(ctx, cursor, pattern, 500).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := c.client.Del(ctx, keys...).Err(); err != nil {
				return err
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}

func escapeRedisGlob(value string) string {
	var result strings.Builder
	result.Grow(len(value) * 2)
	for _, char := range value {
		if strings.ContainsRune("\\*?[]", char) {
			result.WriteByte('\\')
		}
		result.WriteRune(char)
	}
	return result.String()
}
