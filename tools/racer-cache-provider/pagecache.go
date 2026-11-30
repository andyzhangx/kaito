// Copyright (c) KAITO authors.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"container/list"
	"context"
	"errors"
	"sync"
)

// Racer stores and verifies blobs in fixed 16 MiB pages, and every Range
// request makes it open each page the range touches in full. The Model
// Streamer reads one tensor per request, a few MiB each, so without alignment
// Racer opens most pages two or three times. Reading whole pages once and
// serving tensors from them removes that repeated work.
const (
	racerPageBytes        = 16 << 20
	defaultPageCachePages = 64
)

type pageKey struct {
	address string
	index   uint64
}

// page is one whole-page fetch shared by every read that overlaps it. All
// fields except ready, buf and n are guarded by pageCache.mu; buf and n are
// immutable once ready is closed until the last reference is released.
type page struct {
	ready  chan struct{}
	buf    []byte
	n      int
	err    error
	refs   int
	cached bool
	elem   *list.Element
}

// pageCache keeps the most recently used pages so that the reads on either
// side of a page boundary share one fetch. Page buffers are reused once they
// are evicted and no read still copies from them.
type pageCache struct {
	pageBytes uint64
	capacity  int

	mu    sync.Mutex
	pages map[pageKey]*page
	lru   *list.List
	free  [][]byte
}

func newPageCache(pageBytes uint64, capacity int) *pageCache {
	return &pageCache{pageBytes: pageBytes, capacity: capacity, pages: map[pageKey]*page{}, lru: list.New()}
}

// acquire returns the page for key, calling fetch to fill it if no other read
// has. The caller must release the page when it no longer reads from it.
func (c *pageCache) acquire(ctx context.Context, key pageKey, fetch func([]byte) (int, error)) (*page, error) {
	c.mu.Lock()
	if pg, ok := c.pages[key]; ok {
		pg.refs++
		c.lru.MoveToFront(pg.elem)
		c.mu.Unlock()
		select {
		case <-pg.ready:
		case <-ctx.Done():
			c.release(pg)
			return nil, errors.New("Racer read deadline exceeded")
		}
		if pg.err != nil {
			err := pg.err
			c.release(pg)
			return nil, err
		}
		return pg, nil
	}
	pg := &page{ready: make(chan struct{}), refs: 1, cached: true}
	pg.elem = c.lru.PushFront(key)
	c.pages[key] = pg
	c.evictLocked()
	if n := len(c.free); n > 0 {
		pg.buf, c.free = c.free[n-1], c.free[:n-1]
	} else {
		pg.buf = make([]byte, c.pageBytes)
	}
	c.mu.Unlock()

	n, err := fetch(pg.buf)
	if err != nil {
		// Later reads must fetch again instead of seeing this failure.
		c.mu.Lock()
		c.dropLocked(key, pg)
		pg.err = err
		c.mu.Unlock()
	}
	pg.n = n
	close(pg.ready)
	if err != nil {
		c.release(pg)
		return nil, err
	}
	return pg, nil
}

func (c *pageCache) release(pg *page) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pg.refs--
	c.recycleLocked(pg)
}

// clear drops every page. Pages still being read are recycled when released.
func (c *pageCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, pg := range c.pages {
		c.dropLocked(key, pg)
	}
	c.free = nil
}

func (c *pageCache) evictLocked() {
	for c.lru.Len() > c.capacity {
		key := c.lru.Back().Value.(pageKey)
		c.dropLocked(key, c.pages[key])
	}
}

func (c *pageCache) dropLocked(key pageKey, pg *page) {
	if !pg.cached {
		return
	}
	c.lru.Remove(pg.elem)
	delete(c.pages, key)
	pg.cached = false
	c.recycleLocked(pg)
}

func (c *pageCache) recycleLocked(pg *page) {
	if pg.refs > 0 || pg.cached || pg.buf == nil {
		return
	}
	if len(c.free) < c.capacity {
		c.free = append(c.free, pg.buf)
	}
	pg.buf = nil
}

// readPages serves [offset, end) from whole pages. Pages that the read covers
// completely belong to no other read, so they go straight into dst with one
// request. Only the partial pages at either end go through the cache.
func (p *provider) readPages(ctx context.Context, address string, offset, end uint64, dst []byte) error {
	size := p.pages.pageBytes
	first, last := offset/size, (end-1)/size
	// [whole, partial) are the pages dst covers completely.
	whole, partial := (offset+size-1)/size, end/size
	for idx := first; idx <= last; {
		if idx == whole && whole < partial {
			if _, err := p.fetch(ctx, address, whole*size, dst[whole*size-offset:partial*size-offset], false); err != nil {
				return err
			}
			idx = partial
			continue
		}
		if err := p.copyPage(ctx, address, idx, offset, end, dst); err != nil {
			return err
		}
		idx++
	}
	return nil
}

func (p *provider) copyPage(ctx context.Context, address string, idx, offset, end uint64, dst []byte) error {
	size := p.pages.pageBytes
	start := idx * size
	pg, err := p.pages.acquire(ctx, pageKey{address, idx}, func(buf []byte) (int, error) {
		return p.fetch(ctx, address, start, buf, true)
	})
	if err != nil {
		return err
	}
	defer p.pages.release(pg)
	from, to := max(offset, start), min(end, start+size)
	if start+uint64(pg.n) < to {
		return errors.New("Racer blob ends before the requested range")
	}
	copy(dst[from-offset:to-offset], pg.buf[from-start:to-start])
	return nil
}
