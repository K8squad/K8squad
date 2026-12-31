package main

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// buildArchive writes ONE tar archive from files (name -> content) and links (name -> target).
// tar.Writer.Close appends the two zero-block terminator, exactly like the upstream checkpoint
// writer — the fixture therefore exercises the real boundary the concat reader must survive.
func buildArchive(t *testing.T, files map[string]string, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n]))}); err != nil {
			t.Fatalf("write header %s: %v", n, err)
		}
		if _, err := tw.Write([]byte(files[n])); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	linkNames := make([]string, 0, len(links))
	for n := range links {
		linkNames = append(linkNames, n)
	}
	sort.Strings(linkNames)
	for _, n := range linkNames {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o777, Linkname: links[n], Typeflag: tar.TypeSymlink}); err != nil {
			t.Fatalf("write link header %s: %v", n, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	return buf.Bytes()
}

// TestPickMultitarKey pins the object resolution: the durable-dir fs image (both observed
// spellings, compressed or not) wins; every other checkpoint object — checkpoint.img, pages
// images, the rootfs bundle, the manifest — is refused.
func TestPickMultitarKey(t *testing.T) {
	keys := []string{
		"manifest.json",
		"checkpoint.img.zstd",
		"pages_meta.img.zstd",
		"pages.img.zstd",
		"fs/fscheckpoint.pb.zstd",
		"fs/multtar.img.zstd",
		"fs/pages_meta.img.zstd",
		"fs/pages.img.zstd",
		"rootfs/fscheckpoint.pb.zstd",
		"rootfs/multtar.img.zstd",
	}
	got, err := pickMultitarKey(keys)
	if err != nil || got != "fs/multtar.img.zstd" {
		t.Fatalf("pickMultitarKey = (%q, %v), want fs/multtar.img.zstd", got, err)
	}
	// The upstream fixture spelling (one vowel drift) and the uncompressed form both resolve.
	for _, want := range []string{"fs/multitar.img.zstd", "fs/multtar.img", "fs/multitar.img"} {
		if got, err := pickMultitarKey([]string{want, "manifest.json"}); err != nil || got != want {
			t.Fatalf("pickMultitarKey([%s]) = (%q, %v), want %s", want, got, err, want)
		}
	}
	// A rootfs-only bundle is NOT the workspace tree.
	if _, err := pickMultitarKey([]string{"rootfs/multtar.img.zstd", "manifest.json"}); err == nil {
		t.Fatalf("pickMultitarKey(rootfs bundle) = nil error, want refusal")
	}
	if _, err := pickMultitarKey(nil); err == nil {
		t.Fatalf("pickMultitarKey(nil) = nil error, want refusal")
	}
}

// TestSelectSnapshotKeyFullKeys pins the real-world path: S3 ListObjectsV2 returns FULL keys
// (prefix included), and selectSnapshotKey must strip the prefix to match, then re-add it so the
// returned key is GetObject-usable. Regression guard — matching full keys against the relative
// picker found the image in unit tests but never in production.
func TestSelectSnapshotKeyFullKeys(t *testing.T) {
	prefix := "atespaces/default/tags/1cd705dd-498a-49f0-8744-61530e82fcec/"
	full := []string{
		prefix + "manifest.json",
		prefix + "checkpoint.img.zstd",
		prefix + "fs/fscheckpoint.pb.zstd",
		prefix + "fs/multtar.img.zstd",
		prefix + "rootfs/multtar.img.zstd",
	}
	got, err := selectSnapshotKey(prefix, full)
	if want := prefix + "fs/multtar.img.zstd"; err != nil || got != want {
		t.Fatalf("selectSnapshotKey = (%q, %v), want %q", got, err, want)
	}
	// A rootfs image sitting under the same prefix must still be refused — the leading "root"
	// keeps it off the ^fs/ anchor even after the prefix strip.
	if _, err := selectSnapshotKey(prefix, []string{prefix + "rootfs/multtar.img.zstd", prefix + "manifest.json"}); err == nil {
		t.Fatalf("selectSnapshotKey(rootfs only) = nil error, want refusal")
	}
}

// TestExtractMultitarConcatenated pins the multi-volume semantics: two full tar archives (each
// closed with its own zero-block terminator) concatenated into ONE stream extract as one tree —
// the Go twin of tar --ignore-zeros.
func TestExtractMulttarConcatenated(t *testing.T) {
	dst := t.TempDir()
	stream := append(
		buildArchive(t, map[string]string{"a/keep.txt": "first", "a/nested/deep.txt": "nested"}, nil),
		buildArchive(t, map[string]string{"b/second.txt": "second"}, nil)...,
	)
	stream = append(stream, make([]byte, 1024)...) // trailing zero padding, as real writers leave
	if err := extractMultitar(bytes.NewReader(stream), dst); err != nil {
		t.Fatalf("extractMultitar: %v", err)
	}
	for path_, want := range map[string]string{
		filepath.Join(dst, "a/keep.txt"):        "first",
		filepath.Join(dst, "a/nested/deep.txt"): "nested",
		filepath.Join(dst, "b/second.txt"):      "second",
	} {
		b, err := os.ReadFile(path_)
		if err != nil {
			t.Fatalf("read %s: %v", path_, err)
		}
		if string(b) != want {
			t.Fatalf("%s = %q, want %q", path_, b, want)
		}
	}
}

// TestExtractMulttarSymlinksStayInTree — symlinks are preserved but their targets are anchored at
// the extraction root; a target that would escape is refused.
func TestExtractMulttarSymlinksStayInTree(t *testing.T) {
	dst := t.TempDir()
	stream := buildArchive(t, map[string]string{"a/keep.txt": "x"}, map[string]string{"in-tree": "a/keep.txt"})
	if err := extractMultitar(bytes.NewReader(stream), dst); err != nil {
		t.Fatalf("extractMultitar: %v", err)
	}
	target, err := os.Readlink(filepath.Join(dst, "in-tree"))
	if err != nil || target != "a/keep.txt" {
		t.Fatalf("symlink = (%q, %v), want a/keep.txt", target, err)
	}
	evil := buildArchive(t, map[string]string{"a/keep.txt": "x"}, map[string]string{"evil": "../../escape"})
	if err := extractMultitar(bytes.NewReader(evil), t.TempDir()); err == nil {
		t.Fatalf("escaping symlink accepted, want refusal")
	}
}

// TestExtractMulttarRefusesTraversal — a member that would escape the root fails the whole
// extraction, never a partial tree.
func TestExtractMulttarRefusesTraversal(t *testing.T) {
	evil := buildArchive(t, map[string]string{"../evil.txt": "x"}, nil)
	if err := extractMultitar(bytes.NewReader(evil), t.TempDir()); err == nil {
		t.Fatalf("traversal member accepted, want refusal")
	}
}

// TestExtractMulttarAbsoluteNamesAnchored — an absolute member name is anchored at the root (the
// structural twin of tar --no-absolute-names), not refused and not escaped.
func TestExtractMulttarAbsoluteNamesAnchored(t *testing.T) {
	dst := t.TempDir()
	stream := buildArchive(t, map[string]string{"/abs/abs.txt": "x"}, nil)
	if err := extractMultitar(bytes.NewReader(stream), dst); err != nil {
		t.Fatalf("extractMultitar: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "abs/abs.txt")); err != nil {
		t.Fatalf("anchored absolute member missing: %v", err)
	}
}

// TestSwapTree pins the atomic-swap contract: staged entries replace the visible tree, the prior
// tree moves aside intact, and the export's own hidden working dirs never participate.
func TestSwapTree(t *testing.T) {
	target := t.TempDir()
	staging := filepath.Join(target, stagingDirName)
	prev := filepath.Join(target, prevDirName)
	if err := os.MkdirAll(filepath.Join(target, "olddir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := swapTree(target, staging, prev); err != nil {
		t.Fatalf("swapTree: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(target, "new.txt")); err != nil || string(b) != "new" {
		t.Fatalf("new tree not swapped in: (%q, %v)", b, err)
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old entry still visible after swap")
	}
	if b, err := os.ReadFile(filepath.Join(prev, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("prior tree not preserved aside: (%q, %v)", b, err)
	}
	if _, err := os.Stat(filepath.Join(prev, "olddir")); err != nil {
		t.Fatalf("prior dir not preserved aside: %v", err)
	}
}

// TestSwapTreeEmptyStaging — an empty staging swap still honors the aside-first contract: the
// prior tree moves to prev intact (the target is left empty), never half-moved. run() refuses
// empty staged trees before ever calling swapTree (the stagedEntries guard, tested below), so
// this pins swapTree's own primitive contract.
func TestSwapTreeEmptyStaging(t *testing.T) {
	target := t.TempDir()
	staging := filepath.Join(target, stagingDirName)
	prev := filepath.Join(target, prevDirName)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := swapTree(target, staging, prev); err != nil {
		t.Fatalf("swapTree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old entry must move aside on an empty staging swap")
	}
	if b, err := os.ReadFile(filepath.Join(prev, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("prior tree not preserved aside: (%q, %v)", b, err)
	}
}

// TestStagedEntriesGuard — run() refuses an empty staged tree before the swap: an empty fs image
// is likelier a format miss than an empty workspace, and fail-closed beats wiping the prior
// finalized tree.
func TestStagedEntriesGuard(t *testing.T) {
	dir := t.TempDir()
	n, err := stagedEntries(dir)
	if err != nil || n != 0 {
		t.Fatalf("stagedEntries(empty) = (%d, %v), want (0, nil)", n, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := stagedEntries(dir); err != nil || n != 1 {
		t.Fatalf("stagedEntries(1 file) = (%d, %v), want (1, nil)", n, err)
	}
}

// TestConfigFromEnv pins the frozen Job env contract: the four exportjob env vars are required;
// bucket/region/target default; missing credentials fail before any S3 call.
func TestConfigFromEnv(t *testing.T) {
	base := map[string]string{
		"KSQUAD_ATESPACE":       "default",
		"KSQUAD_SNAPSHOT_TAG":   "1cd705dd",
		"KSQUAD_TARGET_DIR":     "/workspace",
		"RUSTFS_ENDPOINT":       "http://rustfs.ate-system.svc:9000",
		"AWS_ACCESS_KEY_ID":     "id",
		"AWS_SECRET_ACCESS_KEY": "secret",
	}
	get := func(over map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := over[k]; ok {
				return v
			}
			return base[k]
		}
	}
	cfg, err := configFromEnv(get(nil))
	if err != nil {
		t.Fatalf("configFromEnv(full) = %v, want nil", err)
	}
	if cfg.Bucket != defaultBucket || cfg.Region != defaultRegion || cfg.TargetDir != "/workspace" {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	for _, missing := range []string{"KSQUAD_ATESPACE", "KSQUAD_SNAPSHOT_TAG", "RUSTFS_ENDPOINT", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		if _, err := configFromEnv(get(map[string]string{missing: ""})); err == nil {
			t.Fatalf("configFromEnv without %s = nil error, want refusal", missing)
		}
	}
}

// TestConfigFromEnvTargetDirDefaults — an unset KSQUAD_TARGET_DIR falls back to the exportjob
// mount point.
func TestConfigFromEnvTargetDirDefaults(t *testing.T) {
	env := map[string]string{
		"KSQUAD_ATESPACE":       "default",
		"KSQUAD_SNAPSHOT_TAG":   "tag",
		"RUSTFS_ENDPOINT":       "http://x",
		"AWS_ACCESS_KEY_ID":     "id",
		"AWS_SECRET_ACCESS_KEY": "secret",
	}
	cfg, err := configFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("configFromEnv: %v", err)
	}
	if cfg.TargetDir != "/workspace" {
		t.Fatalf("TargetDir = %q, want /workspace default", cfg.TargetDir)
	}
}

var _ = io.Discard
var _ = reflect.DeepEqual
var _ = strings.TrimSpace
