package codex

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCatalogPagination(t *testing.T) {
	// A local app-server with one model per page and numeric request IDs.
	const script = `#!/bin/sh
id=0
while IFS= read -r line; do
 case "$line" in
 *initialized*) continue ;;
 *model/list*)
   cursor=null
   case "$SCENARIO" in
     cycle) cursor='"repeat"' ;;
     overflow) cursor="\"$id\"" ;;
     complete) if [ "$id" = 1 ]; then cursor='"next"'; fi ;;
   esac
   result='{"data":[{"id":"model-'$id'"}],"nextCursor":'$cursor'}'
   if [ "$SCENARIO" = missing ]; then result='{}'; fi ;;
 *) result='{}' ;;
 esac
 id=$((id+1))
 printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
`
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"cycle", "overflow", "missing", "complete"} {
		t.Run(scenario, func(t *testing.T) {
			c := NewAppServerClient(AppServerOptions{BinaryPath: path, Env: []string{"SCENARIO=" + scenario}, TerminateGrace: time.Second})
			defer c.Stop()
			models, err := listAllModels(t.Context(), c)
			if scenario == "complete" {
				if err != nil || len(models) != 2 {
					t.Fatalf("expected two models, got %d, %v", len(models), err)
				}
			} else if err == nil || len(models) != 0 {
				t.Fatalf("accepted incomplete catalog with %d models", len(models))
			}
		})
	}
}
