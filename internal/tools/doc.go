package tools

import (
	"bytes"
	"fmt"
	"os"
	"unicode/utf8"
)

// maxDocumentBytes caps how large a file /attach will read. Far past any
// context window; this only guards against pointing /attach at a giant
// artifact (a database dump, a video) by mistake.
const maxDocumentBytes = 20 << 20

// ExtractDocument reads a user-supplied document for prompt attachment and
// returns its plain text. PDFs are extracted through the same pipeline as
// read_file (page markers, table layout preserved); text files pass through
// unchanged. Binary formats return an error with guidance instead of feeding
// the model garbage.
func ExtractDocument(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if fi.Size() > maxDocumentBytes {
		return "", fmt.Errorf("%s is %d MiB — too large to attach (max %d MiB)", path, fi.Size()>>20, maxDocumentBytes>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if isPDF(data) {
		return extractPDFText(path)
	}
	// Office documents (docx/xlsx/pptx/odt) are zip archives; naming them beats
	// a generic "binary" error.
	if bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		return "", fmt.Errorf("%s looks like a zip-based document (docx/xlsx/odt?) — export it to PDF or plain text first", path)
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "", fmt.Errorf("%s is binary — only text files and PDFs can be attached", path)
	}
	return string(data), nil
}
