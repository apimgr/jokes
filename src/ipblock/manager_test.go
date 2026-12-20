package ipblock

import (
	"context"
	"sync"
	"testing"
	"time"
)

type memoryPersistence struct {
	blocks map[string]Block
}

func (p *memoryPersistence) LoadTemporaryIPBlocks(_ context.Context, _ time.Time) ([]Block, error) {
	blocks := make([]Block, 0, len(p.blocks))
	for _, block := range p.blocks {
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func (p *memoryPersistence) RecordTemporaryIPBlock(_ context.Context, block Block) (Block, error) {
	if p.blocks == nil {
		p.blocks = make(map[string]Block)
	}
	if previous, ok := p.blocks[block.IP]; ok {
		block.OffenseCount = previous.OffenseCount + 1
		block.BlockedAt = previous.BlockedAt
		if previous.ExpiresAt != nil && previous.ExpiresAt.After(*block.ExpiresAt) {
			block.ExpiresAt = previous.ExpiresAt
		}
	}
	p.blocks[block.IP] = block
	return block, nil
}

func (p *memoryPersistence) DeleteTemporaryIPBlocks(_ context.Context, ips []string) error {
	for _, ip := range ips {
		delete(p.blocks, ip)
	}
	return nil
}

func TestAllowlistWinsOverPermanentAndTemporaryBlocks(t *testing.T) {
	store := &memoryPersistence{blocks: map[string]Block{
		"192.0.2.3": {IP: "192.0.2.3", Type: BlockTypeTemporary, AutoBlocked: true},
	}}
	manager := NewManager(store)
	manager.Configure(
		[]Entry{{CIDR: "192.0.2.0/24"}},
		[]Entry{{CIDR: "192.0.2.0/24", Description: "blocked range"}},
		FloodSettings{Multiplier: 2},
	)
	if !manager.IsAllowlisted("192.0.2.3") {
		t.Fatal("allowlisted IP was not recognized")
	}
	if _, blocked := manager.IsBlocked("192.0.2.3"); blocked {
		t.Fatal("allowlist did not override permanent and temporary blocks")
	}
	if _, created, err := manager.BlockTemporary(context.Background(), "192.0.2.3", "flood", time.Hour, time.Now()); err != nil || created {
		t.Fatalf("BlockTemporary() for allowlisted address = created %t, err %v", created, err)
	}
}

func TestIPv4MappedCIDRMatchesNormalizedClientAddress(t *testing.T) {
	manager := NewManager(nil)
	manager.Configure(nil, []Entry{{CIDR: "::ffff:192.0.2.0/120"}}, FloodSettings{})
	if block, ok := manager.IsBlocked("192.0.2.8"); !ok || block.CIDR != "192.0.2.0/24" {
		t.Fatalf("mapped CIDR block = %+v, found %t; want normalized IPv4 /24", block, ok)
	}
}

func TestCleanupReleasesExpiredAndAllowlistedBlocks(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	expired := now.Add(-time.Minute)
	active := now.Add(time.Hour)
	store := &memoryPersistence{blocks: map[string]Block{
		"192.0.2.1": {IP: "192.0.2.1", Type: BlockTypeTemporary, ExpiresAt: &expired, AutoBlocked: true},
		"192.0.2.2": {IP: "192.0.2.2", Type: BlockTypeTemporary, ExpiresAt: &active, AutoBlocked: true},
	}}
	manager := NewManager(store)
	manager.Configure([]Entry{{CIDR: "192.0.2.2"}}, nil, FloodSettings{})
	var unblocked int
	manager.SetCallbacks(nil, func(Block) { unblocked++ }, nil)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if unblocked != 2 || len(store.blocks) != 0 {
		t.Fatalf("Load() cleanup = callbacks %d, remaining blocks %v; want 2/0", unblocked, store.blocks)
	}
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		if _, blocked := manager.IsBlocked(ip); blocked {
			t.Fatalf("temporary block %s remained active", ip)
		}
	}
}

func TestRequestFloodCounts429RequestsAndAlertsIndependentOfBlock(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	manager := NewManager(nil)
	manager.Configure(nil, nil, FloodSettings{Multiplier: 2, Window: 10 * time.Second, BlockDuration: time.Hour})
	var events []FloodEvent
	manager.SetCallbacks(nil, nil, func(event FloodEvent) { events = append(events, event) })
	for index := 0; index < 5; index++ {
		flooded, err := manager.ObserveRequest(context.Background(), "203.0.113.9", "read", 2, 100, now.Add(time.Duration(index)*time.Second))
		if err != nil {
			t.Fatalf("ObserveRequest() error = %v", err)
		}
		if flooded != (index == 4) {
			t.Fatalf("request %d flood = %t, want %t", index+1, flooded, index == 4)
		}
	}
	if len(events) != 1 || events[0].IP != "203.0.113.9" || events[0].Class != "read" || events[0].Count != 5 || events[0].Threshold != 4 {
		t.Fatalf("flood events = %+v", events)
	}
	if _, blocked := manager.IsBlocked("203.0.113.9"); blocked {
		t.Fatal("flood alert unexpectedly required a block or blocked when auto_block_ip was false")
	}
}

func TestAllowlistedRequestsAreNotCountedForFloodDetection(t *testing.T) {
	manager := NewManager(nil)
	manager.Configure([]Entry{{CIDR: "198.51.100.8"}}, nil, FloodSettings{Multiplier: 1, Window: time.Minute, AutoBlock: true})
	var events int
	manager.SetCallbacks(nil, nil, func(FloodEvent) { events++ })
	for index := 0; index < 20; index++ {
		flooded, err := manager.ObserveRequest(context.Background(), "198.51.100.8", "write", 1, 1, time.Now())
		if err != nil || flooded {
			t.Fatalf("allowlisted ObserveRequest() = %t, %v", flooded, err)
		}
	}
	if events != 0 || len(manager.requests) != 0 {
		t.Fatalf("allowlisted flood tracking = events %d, entries %d; want 0/0", events, len(manager.requests))
	}
}

func TestRequestFloodPersistsTemporaryBlockWhenEnabled(t *testing.T) {
	store := &memoryPersistence{}
	manager := NewManager(store)
	manager.Configure(nil, nil, FloodSettings{AutoBlock: true, Multiplier: 1, Window: time.Minute, BlockDuration: time.Hour})
	now := time.Now().UTC()
	for index := 0; index < 3; index++ {
		if _, err := manager.ObserveRequest(context.Background(), "203.0.113.10", "write", 2, 100, now.Add(time.Duration(index)*time.Second)); err != nil {
			t.Fatalf("ObserveRequest() error = %v", err)
		}
	}
	block, ok := manager.IsBlocked("203.0.113.10")
	if !ok || block.Type != BlockTypeTemporary || !block.AutoBlocked || block.Reason != "request flood" || block.ExpiresAt == nil || !block.ExpiresAt.After(now) {
		t.Fatalf("request flood block = %+v, found %t", block, ok)
	}
	if stored, ok := store.blocks["203.0.113.10"]; !ok || stored.OffenseCount != 1 {
		t.Fatalf("persisted flood block = %+v, found %t", stored, ok)
	}
}

func TestConcurrentTemporaryBlocksAuditOnlyFirstTransition(t *testing.T) {
	manager := NewManager(nil)
	manager.Configure(nil, nil, FloodSettings{})
	var mu sync.Mutex
	transitions := 0
	manager.SetCallbacks(func(Block) {
		mu.Lock()
		transitions++
		mu.Unlock()
	}, nil, nil)
	var workers sync.WaitGroup
	for range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, _, err := manager.BlockTemporary(context.Background(), "203.0.113.20", "request flood", time.Hour, time.Now()); err != nil {
				t.Errorf("BlockTemporary() error = %v", err)
			}
		}()
	}
	workers.Wait()
	if transitions != 1 {
		t.Fatalf("block transition callbacks = %d, want one", transitions)
	}
	if block, ok := manager.IsBlocked("203.0.113.20"); !ok || block.OffenseCount != 20 {
		t.Fatalf("final temporary block = %+v, found %t; want 20 offenses", block, ok)
	}
}
