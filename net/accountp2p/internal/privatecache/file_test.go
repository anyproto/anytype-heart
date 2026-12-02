package privatecache

import (
	"os"
	"testing"
)

func TestPrivateCacheRoundTrip(t *testing.T) {
	f, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	name := f.Name()
	if _, err = f.Write([]byte("signed packet")); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	f, err = os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !IsPrivate(f, info) {
		t.Fatalf("cannot reload private cache: %v", err)
	}
}
