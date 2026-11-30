package store

import (
	"fmt"
	"strings"
	"testing"
)

// Migration files are numbered 0001, 0002, ... with no gap and no number
// used twice: two branches that each add the "next" migration must not both
// land, because the catalog orders by file name and upgrade fences pin each
// position.
func TestMigrationNumbersAreUniqueAndContiguous(t *testing.T) {
	catalog, err := MigrationCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range catalog {
		want := fmt.Sprintf("%04d_", i+1)
		if !strings.HasPrefix(m.Filename, want) {
			t.Fatalf("migration %d is %s, want prefix %s", i+1, m.Filename, want)
		}
	}
}
