package all

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The UIs do not run a connection's bootstrap statements, so every driver has to. A driver package either reads
// Connection.Bootstrap itself or is a profile of the postgres or mysql driver, which do.
func TestEveryDriverRunsBootstrap(t *testing.T) {
	dirs, err := filepath.Glob("../*")
	if err != nil {
		t.Fatal(err)
	}
	drivers := 0
	for _, dir := range dirs {
		var src strings.Builder
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src.Write(b)
		}
		s := src.String()
		if !strings.Contains(s, "db.Register(") || filepath.Base(dir) == "all" {
			continue
		}
		drivers++
		if !strings.Contains(s, ".Bootstrap") && !strings.Contains(s, "postgres.New(") && !strings.Contains(s, "mysql.New(") {
			t.Errorf("%s never reads Connection.Bootstrap: its bootstrap statements would not run", filepath.Base(dir))
		}
	}
	if drivers < 19 {
		t.Errorf("found %d drivers, want at least 19", drivers)
	}
}
