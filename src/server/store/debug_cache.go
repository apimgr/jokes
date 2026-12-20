package store

import (
	"log"
	"sync/atomic"
	"time"
)

var debugCacheLogging atomic.Bool

// SetDebugCacheLogging controls privacy-preserving replica cache diagnostics.
func SetDebugCacheLogging(enabled bool) { debugCacheLogging.Store(enabled) }

func debugReadCache(result string, started time.Time, err error) {
	if !debugCacheLogging.Load() {
		return
	}
	log.Printf("DEBUG cache operation=read backend=database_replica result=%s duration_ms=%d error=%t", result, time.Since(started).Milliseconds(), err != nil)
}
