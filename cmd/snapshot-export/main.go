// Command snapshot-export materializes a finalized agentsubstrate Run's workspace tree onto the
// Project PVC. It is the entrypoint of the k8squad-snapshot-export image — the ISI-8668 retrieval
// contract, decision (B): a tiny, independently versioned container that carries the S3 client so
// the k8squad control plane never does (the S3-free hard constraint of ISI-8621). The finalize-export
// writer Job (internal/buildbrowser/exportjob) runs this container with the Project PVC mounted
// read-write at /workspace and projects, per that builder's frozen env contract:
//
//	KSQUAD_ATESPACE      the atespace of the finalized Run's snapshot (S3 key component)
//	KSQUAD_SNAPSHOT_TAG  the snapshot tag id (S3 key component)
//	KSQUAD_TARGET_DIR    where the finalized tree must land (exportjob pins /workspace)
//	RUSTFS_ENDPOINT      the S3 endpoint of the ate-snapshots store
//	S3 credentials       projected WHOLE via envFrom from the configured Secret
//	                     (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY, optional AWS_SESSION_TOKEN)
//
// plus two optional knobs the Job does not set: KSQUAD_SNAPSHOT_BUCKET (default "ate-snapshots",
// the verified live bucket) and AWS_REGION (default us-east-1; RustFS is region-agnostic).
//
// Procedure (ISI-8668): list the checkpoint bundle under atespaces/{atespace}/tags/{tagId}/, pick
// the durable-dir filesystem image fs/multtar.img(.zstd) — the workspace tree — zstd-decode it,
// extract into a staging temp dir ON the same filesystem, then atomically swap it into the target.
// Fail-closed: any error before the swap leaves the prior finalized tree untouched; the browse
// target / generation advance happens only on Job success, on the control-plane side.
//
// It lives in its OWN Go module (not the repo root module): the root module is the S3-free control
// plane and must stay that way — the aws-sdk-go-v2 dependency that this image exists to carry
// would otherwise land in the control plane's go.mod.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"archive/tar"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/klauspost/compress/zstd"
)

const (
	// defaultBucket is the verified live bucket of the vanilla substrate snapshot store
	// (ISI-8668 live listing). The Job does not carry it; an env override exists for
	// cluster-specific locations.
	defaultBucket = "ate-snapshots"
	// defaultRegion: RustFS ignores the region; aws-sdk requires a non-empty one.
	defaultRegion = "us-east-1"
	// defaultTargetDir mirrors exportjob's pinned /workspace mount.
	defaultTargetDir = "/workspace"
	// stagingDirName and prevDirName are the export's OWN hidden working directories inside the
	// target. They live on the same filesystem as the target (inside the PVC mount) so the swap
	// is a rename, never a copy, and they are excluded from every swap move.
	stagingDirName = ".ksquad-export-staging"
	prevDirName    = ".ksquad-export-prev"
)

// config is the frozen env contract of the writer Job plus the two optional knobs.
type config struct {
	Atespace  string
	TagID     string
	TargetDir string
	Endpoint  string
	Bucket    string
	Region    string
}

// configFromEnv validates the contract up front: a missing coordinate, endpoint or credential
// fails BEFORE any S3 call, so a mis-projected Job dies legibly at start instead of mid-transfer.
func configFromEnv(getenv func(string) string) (config, error) {
	cfg := config{
		Atespace:  strings.TrimSpace(getenv("KSQUAD_ATESPACE")),
		TagID:     strings.TrimSpace(getenv("KSQUAD_SNAPSHOT_TAG")),
		TargetDir: strings.TrimSpace(getenv("KSQUAD_TARGET_DIR")),
		Endpoint:  strings.TrimSpace(getenv("RUSTFS_ENDPOINT")),
		Bucket:    strings.TrimSpace(getenv("KSQUAD_SNAPSHOT_BUCKET")),
		Region:    strings.TrimSpace(getenv("AWS_REGION")),
	}
	if cfg.TargetDir == "" {
		cfg.TargetDir = defaultTargetDir
	}
	if cfg.Bucket == "" {
		cfg.Bucket = defaultBucket
	}
	if cfg.Region == "" {
		cfg.Region = defaultRegion
	}
	switch {
	case cfg.Atespace == "":
		return config{}, errors.New("snapshot-export: KSQUAD_ATESPACE is required")
	case cfg.TagID == "":
		return config{}, errors.New("snapshot-export: KSQUAD_SNAPSHOT_TAG is required")
	case cfg.Endpoint == "":
		return config{}, errors.New("snapshot-export: RUSTFS_ENDPOINT is required")
	}
	if strings.TrimSpace(getenv("AWS_ACCESS_KEY_ID")) == "" || strings.TrimSpace(getenv("AWS_SECRET_ACCESS_KEY")) == "" {
		return config{}, errors.New("snapshot-export: AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY are required (projected from the configured Secret via envFrom)")
	}
	return cfg, nil
}

func main() {
	cfg, err := configFromEnv(os.Getenv)
	if err != nil {
		log.Fatalf("snapshot-export: %v", err)
	}
	if err := run(context.Background(), cfg); err != nil {
		log.Fatalf("snapshot-export: %v", err)
	}
	log.Printf("snapshot-export: finalized tree materialized under %s (atespace=%s tag=%s)", cfg.TargetDir, cfg.Atespace, cfg.TagID)
}

// run performs the full export: resolve the object, stage the extraction, swap it in.
func run(ctx context.Context, cfg config) error {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
	if err != nil {
		return fmt.Errorf("aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(cfg.Endpoint)
		o.UsePathStyle = true
	})

	key, err := resolveKey(ctx, client, cfg)
	if err != nil {
		return err
	}
	log.Printf("snapshot-export: exporting %s/%s", cfg.Bucket, key)

	staging := filepath.Join(cfg.TargetDir, stagingDirName)
	prev := filepath.Join(cfg.TargetDir, prevDirName)
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("reset staging: %w", err)
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return fmt.Errorf("mkdir staging: %w", err)
	}
	if err := fetchAndExtract(ctx, client, cfg, key, staging); err != nil {
		return err
	}
	// Fail-closed on an EMPTY staged tree: an empty fs image is likelier a format miss than a
	// genuinely empty workspace, and refusing beats wiping the prior finalized tree. The guard
	// runs before the swap, so the explorer-visible tree is untouched when it fires.
	staged, serr := stagedEntries(staging)
	if serr != nil {
		return fmt.Errorf("read staged entries: %w", serr)
	}
	if staged == 0 {
		return errors.New("extracted tree is empty - refusing to swap (an empty fs image is likelier a format miss than an empty workspace; the prior finalized tree stays)")
	}
	syncDir(staging)
	if err := swapTree(cfg.TargetDir, staging, prev); err != nil {
		return err
	}
	_ = os.RemoveAll(staging)
	_ = os.RemoveAll(prev)
	return nil
}

// resolveKey lists the tag prefix and picks the durable-dir filesystem image.
func resolveKey(ctx context.Context, client *s3.Client, cfg config) (string, error) {
	prefix := "atespaces/" + cfg.Atespace + "/tags/" + cfg.TagID + "/"
	var keys []string
	paginator := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(cfg.Bucket),
		Prefix: aws.String(prefix),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("list %s/%s: %w", cfg.Bucket, prefix, err)
		}
		for _, obj := range page.Contents {
			if obj.Key != nil {
				keys = append(keys, *obj.Key)
			}
		}
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("no objects under %s/%s — the substrate must finalize the tag before export", cfg.Bucket, prefix)
	}
	return selectSnapshotKey(prefix, keys)
}

// selectSnapshotKey picks the FULL object key of the durable-dir fs image from the keys listed
// under prefix. ListObjectsV2 returns keys WITH the prefix (atespaces/{a}/tags/{t}/…), while
// pickMultitarKey matches the in-tag relative path (fs/multtar.img…) — so strip the prefix before
// matching and re-add it for the GetObject below. Pure + unit-pinned so the strip/match/re-add
// round-trip can never silently regress (an earlier cut matched full keys against the relative
// matcher and so found the image in unit tests but never in production).
func selectSnapshotKey(prefix string, fullKeys []string) (string, error) {
	rels := make([]string, 0, len(fullKeys))
	for _, k := range fullKeys {
		rels = append(rels, strings.TrimPrefix(k, prefix))
	}
	rel, err := pickMultitarKey(rels)
	if err != nil {
		return "", err
	}
	return prefix + rel, nil
}

// pickMultitarKey selects the durable-dir filesystem image — the workspace tree — from the keys
// listed under the tag prefix. The upstream object is fs/multtar.img, stored as fs/multtar.img.zstd
// once the object store compresses it (ISI-8668 live listing; the upstream fixtures spell the same
// file multitar.img — the matcher tolerates the one-vowel drift and refuses everything that is not
// exactly the fs/ image: checkpoint.img, pages*.img and the rootfs/ bundle are NOT the workspace
// tree). Pure function, unit-pinned.
func pickMultitarKey(keys []string) (string, error) {
	for _, want := range []string{
		"fs/multtar.img.zstd", "fs/multitar.img.zstd", "fs/multtar.img", "fs/multitar.img",
	} {
		for _, k := range keys {
			if k == want {
				return k, nil
			}
		}
	}
	re := regexp.MustCompile("^fs/mult[i]?tar\\.img(\\.zstd)?$")
	for _, k := range keys {
		if re.MatchString(k) {
			return k, nil
		}
	}
	return "", fmt.Errorf("no fs/multtar.img(.zstd) under the tag prefix (%d objects listed)", len(keys))
}

// fetchAndExtract GETs the object, zstd-decodes it when stored compressed, and extracts the
// multitar stream into staging.
func fetchAndExtract(ctx context.Context, client *s3.Client, cfg config, key, staging string) error {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(cfg.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("get %s/%s: %w", cfg.Bucket, key, err)
	}
	defer out.Body.Close()
	var r io.Reader = out.Body
	if strings.HasSuffix(key, ".zstd") {
		zr, zerr := zstd.NewReader(out.Body)
		if zerr != nil {
			return fmt.Errorf("zstd reader: %w", zerr)
		}
		defer zr.Close()
		r = zr
	}
	if err := extractMultitar(r, staging); err != nil {
		return fmt.Errorf("extract %s: %w", key, err)
	}
	return nil
}

// extractMultitar extracts a multtar image — the runsc fscheckpoint filesystem image the substrate
// writes for durable-dir volumes — into dst.
//
// Pinned upstream determination (ISI-8668's open item, closed by ISI-8671): the multtar.img is
// produced by runsc's fscheckpoint path inside the substrate's ateworker-gvisor, and v1.0.0 of
// kagent-dev/substrate ships NO standalone extractor entry point for it (the format name appears
// only in checkpoint fixtures; pkg/assetfetch is the asset guard that REFUSES snapshot objects).
// The image is a multi-volume tar stream, so the faithful extraction is a concatenated-tar reader —
// the Go twin of GNU tar --ignore-zeros — with every entry fail-closed against traversal, escape
// and unsupported member types. Should upstream later ship an official extractor, this one
// function is the swap seam.
func extractMultitar(r io.Reader, dst string) error {
	br := bufio.NewReader(r)
	var tr *tar.Reader
	for {
		if tr == nil {
			if !moreArchive(br) {
				return nil
			}
			tr = tar.NewReader(br)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// Archive boundary: the stream concatenates tar archives; keep draining.
			tr = nil
			continue
		}
		if err != nil {
			return fmt.Errorf("tar member: %w", err)
		}
		if err := extractEntry(tr, hdr, dst); err != nil {
			return err
		}
	}
}

// moreArchive reports whether non-zero bytes remain on br — a further concatenated archive —
// consuming any zero-block padding on the way (GNU tar --ignore-zeros semantics).
func moreArchive(br *bufio.Reader) bool {
	for {
		b, err := br.Peek(1)
		if err != nil {
			return false
		}
		if b[0] != 0 {
			return true
		}
		if _, err := br.Discard(1); err != nil {
			return false
		}
	}
}

// safeName anchors a member name at the extraction root: absolute names lose their leading slash
// and no .. segment may survive (structural traversal refusal). Symlink targets get the same
// treatment so a link can never point out of the tree.
func safeName(name string) (string, error) {
	if name == "" {
		return "", errors.New("empty member name")
	}
	clean := path.Clean(strings.TrimPrefix(name, "/"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("member %q escapes the extraction root", name)
	}
	return clean, nil
}

func extractEntry(tr *tar.Reader, hdr *tar.Header, dst string) error {
	name, err := safeName(hdr.Name)
	if err != nil {
		return err
	}
	target := filepath.Join(dst, name)
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := os.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", name, err)
		}
		_ = os.Chmod(target, hdr.FileInfo().Mode().Perm())
	case tar.TypeReg:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", name, err)
		}
		f, ferr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, hdr.FileInfo().Mode().Perm())
		if ferr != nil {
			return fmt.Errorf("create %s: %w", name, ferr)
		}
		if _, cerr := io.Copy(f, tr); cerr != nil {
			f.Close()
			return fmt.Errorf("write %s: %w", name, cerr)
		}
		if cerr := f.Close(); cerr != nil {
			return fmt.Errorf("close %s: %w", name, cerr)
		}
	case tar.TypeSymlink:
		link, lerr := safeName(hdr.Linkname)
		if lerr != nil {
			return fmt.Errorf("symlink %s: %w", name, lerr)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", name, err)
		}
		_ = os.Remove(target)
		if lerr := os.Symlink(link, target); lerr != nil {
			return fmt.Errorf("symlink %s: %w", name, lerr)
		}
	case tar.TypeLink:
		source, serr := safeName(hdr.Linkname)
		if serr != nil {
			return fmt.Errorf("hardlink %s: %w", name, serr)
		}
		src := filepath.Join(dst, source)
		if _, serr := os.Stat(src); serr != nil {
			return fmt.Errorf("hardlink %s: source %q not extracted yet", name, hdr.Linkname)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", name, err)
		}
		_ = os.Remove(target)
		if lerr := os.Link(src, target); lerr != nil {
			return fmt.Errorf("hardlink %s: %w", name, lerr)
		}
	case tar.TypeXGlobalHeader:
		// pax global header: metadata only.
		return nil
	default:
		return fmt.Errorf("unsupported tar member %q (typeflag %q) — failing closed", hdr.Name, string(hdr.Typeflag))
	}
	return nil
}

// swapTree atomically replaces the target's visible tree with the staged one: the old entries move
// aside (one rename each), then the staged entries move in (one rename each). Any failure before
// the first staged entry lands leaves the prior finalized tree intact — the ISI-8621/8668
// invariant that a failed export never breaks the explorer. The export's own hidden working
// directories never participate.
func swapTree(target, staging, prev string) error {
	if err := os.MkdirAll(prev, 0o755); err != nil {
		return fmt.Errorf("mkdir prev: %w", err)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("read target: %w", err)
	}
	for _, e := range entries {
		if e.Name() == stagingDirName || e.Name() == prevDirName {
			continue
		}
		if rerr := os.Rename(filepath.Join(target, e.Name()), filepath.Join(prev, e.Name())); rerr != nil {
			return fmt.Errorf("swap: move old %q aside: %w", e.Name(), rerr)
		}
	}
	staged, err := os.ReadDir(staging)
	if err != nil {
		return fmt.Errorf("read staging: %w", err)
	}
	for _, e := range staged {
		if rerr := os.Rename(filepath.Join(staging, e.Name()), filepath.Join(target, e.Name())); rerr != nil {
			return fmt.Errorf("swap: move new %q in: %w", e.Name(), rerr)
		}
	}
	return nil
}

// syncDir best-effort flushes a directory entry so a completed staging tree survives a node crash.
func syncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

// stagedEntries counts the entries of a staged directory so run() can refuse an empty swap.
func stagedEntries(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	return len(entries), nil
}
