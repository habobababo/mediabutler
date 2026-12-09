package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLibKey(t *testing.T) {
	a, b := libKey("Two.and.a.Half.Men"), libKey("Two and a Half Men (2003) [tmdbid-2691]")
	if a != b || a == "" {
		t.Fatalf("%q != %q", a, b)
	}
	if libKey("Dragon Ball GT") == libKey("Dragonball Z") {
		t.Fatal("GT und Z müssen getrennt bleiben")
	}
}

// moveFile über Dateisystemgrenzen (tmpfs -> Platte): Kopieren mit Größenprüfung, Quelle weg.
func TestMoveFileCrossFS(t *testing.T) {
	shm := "/dev/shm"
	if st, err := os.Stat(shm); err != nil || !st.IsDir() {
		t.Skip("kein /dev/shm")
	}
	src, err := os.CreateTemp(shm, "mb-move-*")
	if err != nil {
		t.Skip(err)
	}
	data := make([]byte, 5*chunkSize+123)
	src.Write(data)
	src.Close()
	dst := filepath.Join(t.TempDir(), "x.mkv")
	a := &App{}
	a.job.Running = true
	if err := a.moveFile(src.Name(), dst); err != nil {
		os.Remove(src.Name())
		t.Fatal(err)
	}
	if st, err := os.Stat(dst); err != nil || st.Size() != int64(len(data)) {
		t.Fatalf("Ziel falsch: %v", err)
	}
	if exists(src.Name()) {
		t.Fatal("Quelle sollte weg sein")
	}
	if a.job.Done != int64(len(data)) {
		t.Fatalf("Fortschritt %d != %d", a.job.Done, len(data))
	}
}
