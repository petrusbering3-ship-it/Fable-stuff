package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	csvURL   = "https://cdn.rebrickable.com/media/downloads/"
	ldrawURL = "https://library.ldraw.org/library/updates/complete.zip"
)

// Library is everything the app needs to look up sets and build bricks.
type Library struct {
	cat *Catalog
	ld  *LDraw
	res *Resolver
	mk  *Maker
	all *Shelf
}

func (l *Library) Close() {
	if l != nil && l.ld != nil {
		l.ld.Close()
	}
}

type fileMeta struct {
	ETag string `json:"etag"`
	Mod  string `json:"mod"`
	Size int64  `json:"size"`
}
type dataMeta struct {
	Updated time.Time           `json:"updated"`
	Files   map[string]fileMeta `json:"files"`
}

func loadMeta(dir string) dataMeta {
	m := dataMeta{Files: map[string]fileMeta{}}
	if b, err := os.ReadFile(filepath.Join(dir, "data.json")); err == nil {
		json.Unmarshal(b, &m)
	}
	if m.Files == nil {
		m.Files = map[string]fileMeta{}
	}
	return m
}

func dataFiles() (names, urls []string) {
	for _, c := range csvFiles {
		names = append(names, c+".csv.gz")
		urls = append(urls, csvURL+c+".csv.gz")
	}
	return append(names, "complete.zip"), append(urls, ldrawURL)
}

func haveData(dir string) bool {
	names, _ := dataFiles()
	for _, n := range names {
		if st, err := os.Stat(filepath.Join(dir, n)); err != nil || st.Size() == 0 {
			return false
		}
	}
	return true
}

func openLibrary(dir string) (*Library, error) {
	cat, err := openCatalog(dir)
	if err != nil {
		return nil, err
	}
	if len(cat.sets) < 1000 || len(cat.parts) < 1000 || len(cat.inv) < 1000 {
		return nil, errors.New("the set lists look incomplete")
	}
	all, err := openShelf(cat)
	if err != nil {
		return nil, err
	}
	ld, err := openLDraw(filepath.Join(dir, "complete.zip"))
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(filepath.Join(dir, "complete.zip"))
	if err != nil {
		ld.Close()
		return nil, err
	}
	stamp := fmt.Sprintf("%x-%x", st.Size(), st.ModTime().Unix())
	// finished bricks are kept per version of the shape library
	cache := filepath.Join(dir, "bricks", stamp)
	if l, err := os.ReadDir(filepath.Join(dir, "bricks")); err == nil {
		for _, e := range l {
			if e.IsDir() && e.Name() != stamp {
				os.RemoveAll(filepath.Join(dir, "bricks", e.Name()))
			}
		}
	}
	os.MkdirAll(cache, 0o755)
	return &Library{cat: cat, ld: ld, all: all, mk: &Maker{ld: ld, cache: cache},
		res: newResolver(cat, ld, filepath.Join(cache, "numbers.json"))}, nil
}

var httpClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 20 * time.Second}).DialContext,
	TLSHandshakeTimeout:   20 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
}}

func siteName(url string) string {
	if strings.Contains(url, "ldraw") {
		return "library.ldraw.org"
	}
	return "rebrickable.com"
}

// download fetches everything into "<name>.new" files. Files that did not change on the
// server are skipped. Nothing that already works is overwritten yet.
func download(ctx context.Context, dir string, progress progressFn) (dataMeta, []string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return dataMeta{}, nil, fmt.Errorf("Could not make the data folder %s. %w", dir, err)
	}
	old := loadMeta(dir)
	next := dataMeta{Updated: time.Now(), Files: map[string]fileMeta{}}
	names, urls := dataFiles()
	var fresh []string
	total, got := 160<<20, 0 // a guess until the big file tells its size
	for i, n := range names {
		what := "Downloading the set lists"
		if n == "complete.zip" {
			what = "Downloading the 3D brick shapes"
		}
		var meta fileMeta
		var changed bool
		var err error
		for try := 0; try < 3; try++ {
			before := got
			meta, changed, err = fetch(ctx, urls[i], filepath.Join(dir, n), old.Files[n], func(size int64) {
				if n == "complete.zip" && size > 0 {
					total = got + int(size)
				}
			}, func(add int) {
				got += add
				progress(what, min(got, total), total)
			})
			if err == nil || ctx.Err() != nil {
				break
			}
			got = before
			select {
			case <-time.After(time.Duration(2+3*try) * time.Second):
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			return next, nil, ctx.Err()
		}
		if err != nil {
			return next, nil, fmt.Errorf("Could not download from %s. Check your internet connection and try again. (%w)", siteName(urls[i]), err)
		}
		next.Files[n] = meta
		if changed {
			fresh = append(fresh, n)
		}
	}
	return next, fresh, nil
}

func fetch(ctx context.Context, url, path string, old fileMeta, onSize func(int64), onBytes func(int)) (fileMeta, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return old, false, err
	}
	req.Header.Set("User-Agent", "LegoSetPrinter/1.0")
	if st, err := os.Stat(path); err == nil && st.Size() == old.Size && old.Size > 0 {
		if old.ETag != "" {
			req.Header.Set("If-None-Match", old.ETag)
		} else if old.Mod != "" {
			req.Header.Set("If-Modified-Since", old.Mod)
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return old, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return old, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return old, false, fmt.Errorf("the site answered %s", resp.Status)
	}
	onSize(resp.ContentLength)
	f, err := os.Create(path + ".new")
	if err != nil {
		return old, false, err
	}
	// give up if nothing arrives for a while
	stall := time.AfterFunc(60*time.Second, cancel)
	defer stall.Stop()
	buf := make([]byte, 256<<10)
	var n int64
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			stall.Reset(60 * time.Second)
			if _, err = f.Write(buf[:k]); err != nil {
				break
			}
			n += int64(k)
			onBytes(k)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			err = rerr
			break
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && resp.ContentLength > 0 && n != resp.ContentLength {
		err = errors.New("the download stopped halfway")
	}
	if err != nil {
		os.Remove(path + ".new")
		return old, false, err
	}
	return fileMeta{ETag: resp.Header.Get("ETag"), Mod: resp.Header.Get("Last-Modified"), Size: n}, true, nil
}

// install swaps the new files in, keeping the old ones until the new ones are proven good.
func install(dir string, meta dataMeta, fresh []string) (*Library, error) {
	p := func(n, ext string) string { return filepath.Join(dir, n+ext) }
	back := func() {
		for _, n := range fresh {
			if _, err := os.Stat(p(n, ".old")); err == nil {
				os.Remove(p(n, ""))
				os.Rename(p(n, ".old"), p(n, ""))
			}
			os.Remove(p(n, ".new"))
		}
	}
	for _, n := range fresh {
		os.Remove(p(n, ".old"))
		if _, err := os.Stat(p(n, "")); err == nil {
			if err := os.Rename(p(n, ""), p(n, ".old")); err != nil {
				back()
				return nil, err
			}
		}
		if err := os.Rename(p(n, ".new"), p(n, "")); err != nil {
			back()
			return nil, err
		}
	}
	lib, err := openLibrary(dir)
	if err != nil {
		back()
		return nil, err
	}
	for _, n := range fresh {
		os.Remove(p(n, ".old"))
	}
	if b, err := json.Marshal(meta); err == nil {
		os.WriteFile(filepath.Join(dir, "data.json"), b, 0o644)
	}
	return lib, nil
}
