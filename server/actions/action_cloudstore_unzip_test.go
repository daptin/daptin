package actions

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
)

func cloudStoreTestZip(t *testing.T, entries int, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for i := 0; i < entries; i++ {
		header := &zip.FileHeader{Name: fmt.Sprintf("nested/member-%d.txt", i), Method: zip.Deflate}
		header.SetMode(0777 | os.ModeSetuid)
		part, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeCloudStoreTestZip(t *testing.T, raw []byte) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "upload.zip")
	if err := os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestCloudStoreUnzipBudget(t *testing.T) {
	for _, test := range []struct {
		name      string
		entries   int
		content   []byte
		budget    zipExtractionBudget
		wantLimit bool
	}{
		{"exact bytes and entries", 2, []byte("hello"), zipExtractionBudget{10, 2}, false},
		{"combined bytes", 2, []byte("hello"), zipExtractionBudget{9, 2}, true},
		{"entry count", 3, nil, zipExtractionBudget{10, 2}, true},
		{"empty files at zero bytes", 2, nil, zipExtractionBudget{0, 2}, false},
		{"high compression", 1, bytes.Repeat([]byte{0}, 1<<20), zipExtractionBudget{1024, 2}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := cloudStoreTestZip(t, test.entries, test.content)
			target := t.TempDir()
			budget := test.budget
			err := unzip(writeCloudStoreTestZip(t, raw), target, &budget)
			if errors.Is(err, errCloudStoreZipLimit) != test.wantLimit || (!test.wantLimit && err != nil) {
				t.Fatalf("unzip = %v, want limit=%v", err, test.wantLimit)
			}
			var size int64
			if err := filepath.Walk(target, func(_ string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}
				if !info.IsDir() {
					size += info.Size()
					if info.Mode()&(os.ModeSetuid|os.ModeSetgid|0111) != 0 {
						t.Errorf("archive permissions leaked: %v", info.Mode())
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if size > test.budget.bytes {
				t.Fatalf("wrote %d bytes with budget %d", size, test.budget.bytes)
			}
		})
	}
}

func TestCloudStoreUnzipSharesBudgetAcrossArchives(t *testing.T) {
	archive := writeCloudStoreTestZip(t, cloudStoreTestZip(t, 1, []byte("hello")))
	for _, budget := range []zipExtractionBudget{{9, 2}, {10, 1}} {
		if err := unzip(archive, t.TempDir(), &budget); err != nil {
			t.Fatal(err)
		}
		if err := unzip(archive, t.TempDir(), &budget); !errors.Is(err, errCloudStoreZipLimit) {
			t.Fatalf("second archive = %v, want shared budget rejection", err)
		}
	}
}

func TestCloudStoreUnzipRejectsCorruptionAndTraversal(t *testing.T) {
	raw := cloudStoreTestZip(t, 1, []byte("hello"))
	// Corrupt the declared checksum in the central directory.
	corrupt := bytes.Clone(raw)
	central := bytes.Index(corrupt, []byte("PK\x01\x02"))
	corrupt[central+16] ^= 1
	var traversal bytes.Buffer
	writer := zip.NewWriter(&traversal)
	part, err := writer.Create("../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("escape")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{corrupt, traversal.Bytes(), []byte("invalid zip")} {
		budget := zipExtractionBudget{1024, 10}
		if err := unzip(writeCloudStoreTestZip(t, data), filepath.Join(t.TempDir(), "target"), &budget); err == nil {
			t.Fatal("accepted invalid ZIP")
		}
	}
}

func TestCloudStoreZipUploadRejectsBeforeCopy(t *testing.T) {
	// Each archive is individually within the entry limit; together they exceed it.
	raw := cloudStoreTestZip(t, cloudStoreZipMaxEntries/2+1, nil)
	root, cache := t.TempDir(), t.TempDir()
	t.Setenv("DAPTIN_CACHE_FOLDER", cache)
	files := []interface{}{}
	for _, name := range []string{"first.zip", "second.zip"} {
		files = append(files, map[string]interface{}{"name": name, "file": base64.StdEncoding.EncodeToString(raw)})
	}
	_, responses, errs := (&fileUploadActionPerformer{}).DoAction(actionresponse.Outcome{}, map[string]interface{}{
		"root_path": root, "store_type": "local", "store_provider": "localstore", "path": "", "file": files,
	}, nil)
	if len(errs) != 1 || len(responses) != 0 {
		t.Fatalf("responses=%v errors=%v", responses, errs)
	}
	var httpErr api2go.HTTPError
	if !errors.As(errs[0], &httpErr) || httpErr.Status() != http.StatusRequestEntityTooLarge {
		t.Fatalf("error=%v, want HTTP 413", errs[0])
	}
	for _, dir := range []string{root, cache} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("rejected upload left files: %s %v %v", dir, entries, err)
		}
	}
}

func TestCloudStoreZipUploadExtractsAndCleansStaging(t *testing.T) {
	root, cache := t.TempDir(), t.TempDir()
	t.Setenv("DAPTIN_CACHE_FOLDER", cache)
	raw := cloudStoreTestZip(t, 2, []byte("hello"))
	_, _, errs := (&fileUploadActionPerformer{}).DoAction(actionresponse.Outcome{}, map[string]interface{}{
		"root_path": root, "store_type": "local", "store_provider": "localstore", "path": "", "file": []interface{}{
			map[string]interface{}{"name": "upload.zip", "file": base64.StdEncoding.EncodeToString(raw)},
		},
	}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for i := 0; i < 2; i++ {
		name := filepath.Join(root, "nested", fmt.Sprintf("member-%d.txt", i))
		waitForPathState(t, name, true)
		if got, err := os.ReadFile(name); err != nil || string(got) != "hello" {
			t.Fatalf("extracted=%q %v", got, err)
		}
	}
	waitForPathState(t, filepath.Join(root, "upload.zip"), true)
	if got, err := os.ReadFile(filepath.Join(root, "upload.zip")); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("archive changed: %v", err)
	}
	// The old implementation kept this directory for ten minutes.
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		waitForPathState(t, filepath.Join(cache, entry.Name()), false)
	}
}

func TestCloudStoreUploadCleansStagingAfterTransferFailure(t *testing.T) {
	root, cache := t.TempDir(), t.TempDir()
	t.Setenv("DAPTIN_CACHE_FOLDER", cache)
	// A directory occupying the destination file makes the asynchronous copy fail.
	if err := os.Mkdir(filepath.Join(root, "blocked"), 0755); err != nil {
		t.Fatal(err)
	}
	_, _, errs := (&fileUploadActionPerformer{}).DoAction(actionresponse.Outcome{}, map[string]interface{}{
		"root_path": root, "store_type": "local", "store_provider": "localstore", "path": "", "file": []interface{}{
			map[string]interface{}{"name": "blocked", "file": "aGVsbG8="},
		},
	}, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		waitForPathState(t, filepath.Join(cache, entry.Name()), false)
	}
	if info, err := os.Stat(filepath.Join(root, "blocked")); err != nil || !info.IsDir() {
		t.Fatalf("destination directory changed: %v %v", info, err)
	}
}

func TestCloudStoreUnzipCountsDirectoriesAndRepeatedNames(t *testing.T) {
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for i := 0; i < 3; i++ {
		if _, err := writer.Create("repeated/"); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	budget := zipExtractionBudget{1024, 2}
	if err := unzip(writeCloudStoreTestZip(t, buf.Bytes()), t.TempDir(), &budget); !errors.Is(err, errCloudStoreZipLimit) {
		t.Fatalf("directory entries evaded limit: %v", err)
	}
}

func TestCloudStoreUnzipClosesArchive(t *testing.T) {
	fdPath := "/proc/self/fd"
	if _, err := os.Stat(fdPath); err != nil {
		fdPath = "/dev/fd"
	}
	before, err := os.ReadDir(fdPath)
	if err != nil {
		t.Skip("descriptor inventory unavailable")
	}
	archive := writeCloudStoreTestZip(t, cloudStoreTestZip(t, 1, []byte("hello")))
	for i := 0; i < 32; i++ {
		budget := zipExtractionBudget{1024, 10}
		if err := unzip(archive, t.TempDir(), &budget); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.ReadDir(fdPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > len(before)+4 {
		t.Fatalf("archive descriptors leaked: before=%d after=%d", len(before), len(after))
	}
}

func TestCloudStoreZipEntryDoesNotTrustDeclaredSize(t *testing.T) {
	raw := cloudStoreTestZip(t, 1, bytes.Repeat([]byte("x"), 1024))
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	reader.File[0].UncompressedSize64 = 1
	budget := zipExtractionBudget{16, 1}
	destination := filepath.Join(t.TempDir(), "file")
	if err := extractCloudStoreZipEntry(reader.File[0], destination, &budget); err == nil {
		t.Fatal("accepted understated ZIP size")
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 16 {
		t.Fatalf("wrote %d bytes beyond actual byte budget", info.Size())
	}
}
