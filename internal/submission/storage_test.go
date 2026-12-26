package submission

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"SOJ/internal/problem"
)

func TestReadLimitedObjectReturnsCloseError(t *testing.T) {
	closeErr := errors.New("close test archive")
	body := &closeErrorReadCloser{Reader: strings.NewReader("archive"), err: closeErr}
	if _, err := readLimitedObject(body, 1024); !errors.Is(err, closeErr) {
		t.Fatalf("readLimitedObject error = %v, want close error %v", err, closeErr)
	}
}

func TestLoadArchiveAppliesProblemLimits(t *testing.T) {
	archive := snapshotZipArchive(t, map[string]string{
		"1.in":  "1 1\n",
		"1.ans": "2\n",
	})

	cases, findings := problem.LoadArchive(bytes.NewReader(archive), int64(len(archive)), problem.ArchiveOptions{TimeLimit: 10 * time.Second, MemoryKB: 262144})
	if err := problem.ArchiveFindingsError(findings); err != nil {
		t.Fatalf("LoadArchive returned error: %v", err)
	}
	if len(cases) != 1 {
		t.Fatalf("cases = %d, want 1", len(cases))
	}
	if cases[0].TimeLimit != 10*time.Second || cases[0].MemoryKB != 262144 {
		t.Fatalf("case limits = %s/%d, want 10s/262144", cases[0].TimeLimit, cases[0].MemoryKB)
	}
}

func snapshotZipArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for name, content := range files {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		if _, err := file.Write([]byte(content)); err != nil {
			t.Fatalf("write zip entry: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

type closeErrorReadCloser struct {
	io.Reader
	err error
}

func (r *closeErrorReadCloser) Close() error {
	return r.err
}
