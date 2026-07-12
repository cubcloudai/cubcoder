package tools

import (
	"os"
	"strings"
	"testing"
)

func TestExtractDocumentText(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/notes.md"
	if err := os.WriteFile(path, []byte("# Plan\n\nship the thing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	text, err := ExtractDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	if text != "# Plan\n\nship the thing\n" {
		t.Errorf("text file must pass through unchanged, got %q", text)
	}
}

func TestExtractDocumentPDF(t *testing.T) {
	text, err := ExtractDocument("testdata/report.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Revenue") || !strings.Contains(text, "--- page 2 ---") {
		t.Errorf("PDF must extract with page markers:\n%s", text)
	}
}

func TestExtractDocumentBinary(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/blob.bin"
	if err := os.WriteFile(path, []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractDocument(path); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Errorf("binary file must be refused with a 'binary' error, got %v", err)
	}
}

func TestExtractDocumentZipDoc(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/report.docx"
	if err := os.WriteFile(path, []byte("PK\x03\x04rest-of-zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractDocument(path); err == nil || !strings.Contains(err.Error(), "docx") {
		t.Errorf("zip-based document must be refused with format guidance, got %v", err)
	}
}

func TestExtractDocumentDirectory(t *testing.T) {
	if _, err := ExtractDocument(t.TempDir()); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("directory must be refused, got %v", err)
	}
}
