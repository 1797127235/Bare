package dirfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/1797127235/bare/packages/mount/vfs"
)

func TestMaterializeWritesTreeWithFinalModes(t *testing.T) {
	root := &vfs.Node{Name: "bare", Mode: fs.ModeDir | 0755, Children: []*vfs.Node{
		{Name: "tools", Mode: fs.ModeDir | 0555, Children: []*vfs.Node{
			{Name: "echo:echo", Mode: 0555, Data: []byte("#!/bin/sh\n")},
		}},
		{Name: "meter", Mode: 0444, Data: []byte("{}")},
	}}
	target := filepath.Join(t.TempDir(), "mnt")
	t.Cleanup(func() { _ = Remove(target) })
	if err := Materialize(root, target); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(target, "tools", "echo:echo")
	data, err := os.ReadFile(stub)
	if err != nil || string(data) != "#!/bin/sh\n" {
		t.Fatalf("stub content wrong: %q %v", data, err)
	}
	info, _ := os.Stat(stub)
	if info.Mode().Perm() != 0555 {
		t.Errorf("stub mode: want 0555, got %o", info.Mode().Perm())
	}
	dinfo, _ := os.Stat(filepath.Join(target, "tools"))
	if dinfo.Mode().Perm() != 0555 {
		t.Errorf("read-only dir must end at 0555, got %o", dinfo.Mode().Perm())
	}
	m, _ := os.ReadFile(filepath.Join(target, "meter"))
	if string(m) != "{}" {
		t.Errorf("meter content: %q", m)
	}
}

func TestMaterializeRejectsNonEmptyTarget(t *testing.T) {
	target := t.TempDir()
	os.WriteFile(filepath.Join(target, "existing"), []byte("x"), 0644)
	root := &vfs.Node{Name: "bare", Mode: fs.ModeDir | 0755}
	if err := Materialize(root, target); err == nil {
		t.Fatal("must refuse to overwrite a non-empty directory")
	}
}

func TestRefreshFileUpdatesReadOnlyResource(t *testing.T) {
	root := &vfs.Node{Name: "bare", Mode: fs.ModeDir | 0755, Children: []*vfs.Node{
		{Name: "resources", Mode: fs.ModeDir | 0555, Children: []*vfs.Node{
			{Name: "svc", Mode: fs.ModeDir | 0555, Children: []*vfs.Node{
				{Name: "item.txt", Mode: 0444, Data: []byte("old")},
			}},
		}},
	}}
	target := filepath.Join(t.TempDir(), "mnt")
	t.Cleanup(func() { _ = Remove(target) })
	if err := Materialize(root, target); err != nil {
		t.Fatal(err)
	}
	if err := RefreshFile(target, filepath.Join("resources", "svc", "item.txt"), []byte("new-content")); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(target, "resources", "svc", "item.txt")
	got, err := os.ReadFile(p)
	if err != nil || string(got) != "new-content" {
		t.Fatalf("refreshed content wrong: %q %v", got, err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0444 {
		t.Errorf("refreshed file mode: want 0444, got %o", fi.Mode().Perm())
	}
	if dfi, _ := os.Stat(filepath.Dir(p)); dfi.Mode().Perm() != 0555 {
		t.Errorf("parent dir mode should restore to 0555, got %o", dfi.Mode().Perm())
	}
}
