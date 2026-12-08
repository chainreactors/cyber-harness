package proxy

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	traffic "github.com/chainreactors/cyber/aop/traffic"
)

func TestBoundedFlowHydratesOnlyWithinBudget(t *testing.T) {
	store := NewFlowStore(2)
	if err := store.SetBodyDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	add := func(body []byte) Flow {
		file, err := os.CreateTemp(t.TempDir(), "capture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = file.Write(body); err != nil {
			t.Fatal(err)
		}
		if err = file.Close(); err != nil {
			t.Fatal(err)
		}
		return store.addFiles(Flow{Flow: &traffic.Flow{Complete: true, Request: &traffic.HttpRequest{Method: "GET", Url: "http://local.test/"}, Response: &traffic.HttpResponse{StatusCode: 200, Body: body}}}, [2]*os.File{nil, file})
	}
	small := add(bytes.Repeat([]byte("s"), maxBodySnip+8))
	bounded := store.BoundedFlow(small, int64(maxBodySnip+8))
	if !bounded.Complete || len(bounded.Response.Body) != maxBodySnip+8 {
		t.Fatalf("small body lost: %v", bounded)
	}
	large := add(bytes.Repeat([]byte("l"), maxBodySnip*4))
	preview := store.BoundedFlow(large, int64(maxBodySnip*2))
	if preview.Complete || len(preview.Response.Body) > maxBodySnip || !strings.Contains(preview.Error, "preview") {
		t.Fatal("large body hydrated without bound")
	}
	rows := store.After(0)
	rows[0].Response.Body[0] = 'x'
	if store.After(0)[0].Response.Body[0] == 'x' {
		t.Fatal("After aliases owned storage")
	}
	_ = add([]byte("new"))
	if rows := store.After(1); len(rows) != 2 || rows[0].Id != "2" || rows[1].Id != "3" {
		t.Fatal("cursor/eviction order changed")
	}
	if store.BoundedFlow(small, 100000).Complete {
		t.Fatal("evicted body reported complete")
	}
	if err := os.Remove(filepath.Join(store.BodyDir(), "body", large.Id+".resp")); err != nil {
		t.Fatal(err)
	}
	if store.BoundedFlow(large, 100000).Complete {
		t.Fatal("missing file reported complete")
	}
}
