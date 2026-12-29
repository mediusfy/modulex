package agentcli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDiscover_ReportsModules(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":         "module example.com/demo\n\ngo 1.26\n",
		"plugins/go.mod": "module example.com/demo/plugins\n\ngo 1.26\n",
	} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repo, err := Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.Modules) != 2 {
		t.Fatalf("Modules = %+v, want 2", repo.Modules)
	}
}
