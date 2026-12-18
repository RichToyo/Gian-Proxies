package customscan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestReadBoundedNoSymlinkAndWalk(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "CLAUDE.md")
	if err := os.WriteFile(realFile, []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(dir, "link.md")
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatal(err)
	}

	data, st := ReadBoundedNoSymlink(realFile, 1024)
	if st != FileOK || string(data) != "hello world\n" {
		t.Fatalf("unexpected real file read: state=%s data=%q", st, string(data))
	}
	_, st = ReadBoundedNoSymlink(linkFile, 1024)
	if st != FileMissing {
		t.Fatalf("expected symlink to be rejected as missing, got %s", st)
	}
	_, st = ReadBoundedNoSymlink(realFile, 5)
	if st != FileOversized {
		t.Fatalf("expected oversized state, got %s", st)
	}

	head, trunc, ok := ReadHeadNoSymlink(realFile, 5)
	if !ok || !trunc || head != "hello" {
		t.Fatalf("unexpected head read: ok=%v trunc=%v head=%q", ok, trunc, head)
	}
	if _, _, ok := ReadHeadNoSymlink(linkFile, 100); ok {
		t.Fatalf("expected ReadHeadNoSymlink to reject symlink")
	}

	// Walk must skip symlinks and enforce maxEntries cap.
	var visited []string
	capped, err := WalkDirectories(context.Background(), dir, 10, nil, func(fullPath string, _ os.FileInfo) error {
		visited = append(visited, filepath.Base(fullPath))
		return nil
	})
	if err != nil || capped {
		t.Fatalf("walk failed: capped=%v err=%v", capped, err)
	}
	if len(visited) != 1 || visited[0] != "CLAUDE.md" {
		t.Fatalf("expected only CLAUDE.md visited, got %+v", visited)
	}

	// Entry cap triggers capped=true.
	for i := 0; i < 5; i++ {
		_ = os.WriteFile(filepath.Join(dir, "f"+string(rune('a'+i))+".md"), []byte("x"), 0o600)
	}
	capped, err = WalkDirectories(context.Background(), dir, 2, nil, nil)
	if err != nil || !capped {
		t.Fatalf("expected capped=true with maxEntries=2, got capped=%v err=%v", capped, err)
	}
}

func TestAncestorSymlinkOversizedAndIncrementalCap(t *testing.T) {
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "secret.md")
	if err := os.WriteFile(secretFile, []byte("top secret payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	// Ancestor directory symlink pointing outside root.
	linkDir := filepath.Join(root, "escape")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	escapedPath := filepath.Join(linkDir, "secret.md")

	if _, st := ReadBoundedNoSymlink(escapedPath, 1024); st != FileMissing {
		t.Fatalf("expected ancestor symlink read to be rejected as missing, got %s", st)
	}
	if _, _, ok := ReadHeadNoSymlink(escapedPath, 1024); ok {
		t.Fatalf("expected ReadHeadNoSymlink to reject ancestor symlink")
	}
	if OpenReadable(escapedPath) {
		t.Fatalf("expected OpenReadable to reject ancestor symlink")
	}
	if _, err := OpenNoFollowInRoot(root, filepath.Join("escape", "secret.md")); err == nil {
		t.Fatalf("expected OpenNoFollowInRoot to reject ancestor symlink")
	}
	// WalkDirectories must not descend into symlinked root or symlinked subdirectory.
	var walked []string
	capped, err := WalkDirectories(context.Background(), linkDir, 100, nil, func(fullPath string, _ os.FileInfo) error {
		walked = append(walked, fullPath)
		return nil
	})
	if err != nil || capped || len(walked) != 0 {
		t.Fatalf("expected symlinked root walk to visit nothing, got capped=%v err=%v walked=%v", capped, err, walked)
	}

	// Oversized file checked via bounded FD read.
	bigFile := filepath.Join(root, "big.md")
	if err := os.WriteFile(bigFile, []byte(strings.Repeat("Z", 128)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, st := ReadBoundedNoSymlink(bigFile, 64); st != FileOversized {
		t.Fatalf("expected FileOversized, got %s", st)
	}
	head, trunc, ok := ReadHeadNoSymlink(bigFile, 32)
	if !ok || !trunc || len(head) != 32 {
		t.Fatalf("expected truncated 32-byte head, got ok=%v trunc=%v len=%d", ok, trunc, len(head))
	}

	// Large directory honors incremental entry cap without visiting more than maxEntries.
	manyDir := filepath.Join(root, "many")
	if err := os.MkdirAll(manyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		name := filepath.Join(manyDir, "item-"+string(rune('a'+i/26))+string(rune('a'+i%26))+".md")
		if err := os.WriteFile(name, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	visitedCount := 0
	capped, err = WalkDirectories(context.Background(), manyDir, 15, nil, func(_ string, _ os.FileInfo) error {
		visitedCount++
		return nil
	})
	if err != nil || !capped || visitedCount != 15 {
		t.Fatalf("expected capped=true and visitedCount=15, got capped=%v err=%v visited=%d", capped, err, visitedCount)
	}

	// P1-J: Confined RELATIVE ancestor symlink, RELATIVE leaf symlink, and RELATIVE linked root
	// (os.Root.Open normally follows confined relative symlinks; component-wise O_NOFOLLOW must reject ALL three!).
	realSub := filepath.Join(root, "real_sub")
	if err := os.MkdirAll(realSub, 0o700); err != nil {
		t.Fatal(err)
	}
	realDoc := filepath.Join(realSub, "doc.md")
	if err := os.WriteFile(realDoc, []byte("confined fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	relAncLink := filepath.Join(root, "rel_anc")
	if err := os.Symlink("real_sub", relAncLink); err != nil {
		t.Fatal(err)
	}
	relLeafLink := filepath.Join(realSub, "rel_leaf.md")
	if err := os.Symlink("doc.md", relLeafLink); err != nil {
		t.Fatal(err)
	}

	if data, st := ReadBoundedNoSymlink(filepath.Join(relAncLink, "doc.md"), 1024); st != FileMissing {
		t.Fatalf("P1-J violation: relative ancestor symlink returned state=%s data=%q", st, string(data))
	}
	if data, st := ReadBoundedNoSymlink(relLeafLink, 1024); st != FileMissing {
		t.Fatalf("P1-J violation: relative leaf symlink returned state=%s data=%q", st, string(data))
	}
	if _, err := OpenNoFollowInRoot(root, filepath.Join("rel_anc", "doc.md")); err == nil {
		t.Fatalf("P1-J violation: OpenNoFollowInRoot followed confined relative ancestor symlink")
	}
	if _, err := OpenNoFollowInRoot(root, filepath.Join("real_sub", "rel_leaf.md")); err == nil {
		t.Fatalf("P1-J violation: OpenNoFollowInRoot followed confined relative leaf symlink")
	}
	var linkedWalk []string
	capped, err = WalkDirectories(context.Background(), relAncLink, 100, nil, func(fullPath string, _ os.FileInfo) error {
		linkedWalk = append(linkedWalk, fullPath)
		return nil
	})
	if err != nil || capped || len(linkedWalk) != 0 {
		t.Fatalf("P1-J violation: WalkDirectories on relative symlinked root visited %v", linkedWalk)
	}
}

func TestFrontmatterAndRedactionAndTOML(t *testing.T) {
	doc := "---\nname: \"my-skill\"\ndescription: 'Does useful things'\npaths: [\"src/**\", \"lib/**\"]\n---\n# Heading\nFallback line\n"
	name, desc := ParseSkillFrontmatter(doc)
	if name != "my-skill" || desc != "Does useful things" {
		t.Fatalf("unexpected frontmatter: name=%q desc=%q", name, desc)
	}
	paths := ParseRulePaths(doc)
	if len(paths) != 2 || paths[0] != "src/**" || paths[1] != "lib/**" {
		t.Fatalf("unexpected paths: %+v", paths)
	}
	if fb := FallbackDescription(doc); fb != "Fallback line" {
		t.Fatalf("unexpected fallback description: %q", fb)
	}

	cmd := `API_KEY=secret123456789 curl -H "Authorization: Bearer tok_1234567890abcdef" --token mysecret123 https://user:pass@example.com/hook?key=abc`
	redacted := RedactShellCommandText(cmd)
	for _, secret := range []string{"secret123456789", "tok_1234567890abcdef", "mysecret123", "user:pass", "key=abc"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("secret %q leaked in redacted command: %s", secret, redacted)
		}
	}

	id1 := proxysdk.StableCustomizationID("claude", "skill", "user", "/home/.claude/skills/foo/SKILL.md", "foo")
	if !proxysdk.IsCustomizationStableID(id1) {
		t.Fatalf("invalid stable ID: %s", id1)
	}

	tomlSrc := `
extra_skill_dirs = ["/opt/skills", "/tmp/more"]

[[hooks]]
event = "PreToolUse"
matcher = "Bash"
command = "echo ok"
timeout = 5000
`
	parsed := ParseKimiConfigTOML(tomlSrc)
	if parsed.Malformed {
		t.Fatalf("expected valid TOML parse")
	}
	if len(parsed.ExtraSkillDirs) != 2 || parsed.ExtraSkillDirs[0] != "/opt/skills" {
		t.Fatalf("unexpected extra_skill_dirs: %+v", parsed.ExtraSkillDirs)
	}
	if len(parsed.Hooks) != 1 || parsed.Hooks[0].Event != "PreToolUse" || *parsed.Hooks[0].Timeout != 5000 {
		t.Fatalf("unexpected hooks: %+v", parsed.Hooks)
	}
}
