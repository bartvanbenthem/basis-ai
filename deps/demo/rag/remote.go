package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// remoteFile is an io.ReaderAt over HTTP range requests, so parquet-go reads
// only the parts of a remote file it needs. Reads go through blocks of
// blockSize, the last few kept, because parquet-go reads a column's pages in
// many small, mostly sequential reads.
type remoteFile struct {
	url     string
	size    int64
	client  *http.Client
	fetched atomic.Int64 // bytes downloaded

	mu     sync.Mutex
	blocks map[int64][]byte
	order  []int64 // least recently used first
}

const (
	blockSize  = 8 << 20
	keepBlocks = 8
)

func openRemote(ctx context.Context, url string) (*remoteFile, error) {
	f := &remoteFile{url: url, client: &http.Client{Timeout: 10 * time.Minute}, blocks: map[int64][]byte{}}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	if f.size, err = strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64); err != nil || f.size <= 0 {
		return nil, fmt.Errorf("%s: no Content-Length", url)
	}
	// Hugging Face redirects to signed CDN URLs that expire: every range
	// request follows the redirect again rather than keeping one.
	return f, nil
}

func (f *remoteFile) Size() int64 { return f.size }

func (f *remoteFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && off+int64(n) < f.size {
		pos := off + int64(n)
		b, err := f.block(pos / blockSize)
		if err != nil {
			return n, err
		}
		n += copy(p[n:], b[pos%blockSize:])
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *remoteFile) block(i int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.blocks[i]; ok {
		f.touch(i)
		return b, nil
	}
	start := i * blockSize
	end := min(start+blockSize, f.size) - 1
	var b []byte
	var err error
	for attempt := range 5 {
		if b, err = f.get(start, end); err == nil {
			break
		}
		time.Sleep(backoff(attempt))
	}
	if err != nil {
		return nil, err
	}
	f.fetched.Add(int64(len(b)))
	f.blocks[i] = b
	f.touch(i)
	if len(f.order) > keepBlocks {
		delete(f.blocks, f.order[0])
		f.order = f.order[1:]
	}
	return b, nil
}

func (f *remoteFile) touch(i int64) {
	for j, k := range f.order {
		if k == i {
			f.order = append(f.order[:j], f.order[j+1:]...)
			break
		}
	}
	f.order = append(f.order, i)
}

func (f *remoteFile) get(start, end int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, f.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("%s: range %d-%d: %s", f.url, start, end, resp.Status)
	}
	b, err := io.ReadAll(resp.Body)
	if err == nil && int64(len(b)) != end-start+1 {
		err = fmt.Errorf("%s: range %d-%d: got %d bytes", f.url, start, end, len(b))
	}
	return b, err
}
