package store

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"
)

func TestDebugReadCacheLogsBoundedOutcome(t *testing.T) {
	previousWriter := log.Writer()
	previousEnabled := debugCacheLogging.Load()
	var output bytes.Buffer
	log.SetOutput(&output)
	SetDebugCacheLogging(true)
	t.Cleanup(func() {
		SetDebugCacheLogging(previousEnabled)
		log.SetOutput(previousWriter)
	})
	debugReadCache("hit", time.Now(), nil)
	message := output.String()
	for _, expected := range []string{"operation=read", "backend=database_replica", "result=hit", "error=false"} {
		if !strings.Contains(message, expected) {
			t.Errorf("cache diagnostic lacks %q: %s", expected, message)
		}
	}
	for _, forbidden := range []string{"SELECT", "192.0.2.1", "token", "secret"} {
		if strings.Contains(message, forbidden) {
			t.Errorf("cache diagnostic contains forbidden detail %q: %s", forbidden, message)
		}
	}
}
