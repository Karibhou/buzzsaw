package ghactions

import (
	"os"
	"path/filepath"
	"testing"
)

type cachePayload struct {
	N int    `json:"n"`
	S string `json:"s"`
}

func TestDirCacheRoundTrip(t *testing.T) {
	c := DirCache{Dir: filepath.Join(t.TempDir(), "nested", "cache")}
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("expected miss before save")
	}
	c.Save("k", cachePayload{N: 3, S: "x"})
	if !c.Load("k", &got) || got.N != 3 || got.S != "x" {
		t.Fatalf("round trip got %+v", got)
	}
	var other cachePayload
	if c.Load("other", &other) {
		t.Fatal("distinct keys must not collide")
	}
}

func TestDirCacheOverwriteLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	c := DirCache{Dir: dir}
	c.Save("k", cachePayload{N: 1})
	c.Save("k", cachePayload{N: 2})
	var got cachePayload
	if !c.Load("k", &got) || got.N != 2 {
		t.Fatalf("got %+v", got)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 {
		t.Fatalf("want 1 file, got %d", len(ents))
	}
}

func TestDirCacheCorruptEntryIsMiss(t *testing.T) {
	c := DirCache{Dir: t.TempDir()}
	if err := os.WriteFile(c.path("k"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("corrupt entry must be a miss")
	}
}

func TestDirCacheSaveFailuresAreIgnored(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Dir is a regular file, so MkdirAll fails; Save must not panic.
	DirCache{Dir: file}.Save("k", cachePayload{N: 1})
	// Unmarshalable value: Save must not write anything.
	c := DirCache{Dir: filepath.Join(dir, "c")}
	c.Save("k", make(chan int))
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("unmarshalable value must not be cached")
	}
}

func TestNopCacheNeverHits(t *testing.T) {
	var c Cache = NopCache{}
	c.Save("k", cachePayload{N: 1})
	var got cachePayload
	if c.Load("k", &got) {
		t.Fatal("NopCache must always miss")
	}
}
