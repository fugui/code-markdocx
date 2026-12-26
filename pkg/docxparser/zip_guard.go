package docxparser

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"path"
	"strings"

	"code-markdocx/pkg/pathutil"
)

const (
	MaxZipFiles            = 2000
	MaxSingleEntryBytes    = 50 * 1024 * 1024  // 50 MB
	MaxTotalUncompressByte = 200 * 1024 * 1024 // 200 MB
)

// ole2Magic identifies legacy Microsoft Office Compound Binary Format (.doc / .xls / encrypted OOXML).
var ole2Magic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}

// ZipLimits configures zip-bomb safety limits when opening OOXML containers.
type ZipLimits struct {
	MaxFiles                  int
	MaxSingleEntryBytes       int64
	MaxTotalUncompressedBytes uint64
}

func (l ZipLimits) withDefaults() ZipLimits {
	if l.MaxFiles <= 0 {
		l.MaxFiles = MaxZipFiles
	}
	if l.MaxSingleEntryBytes <= 0 {
		l.MaxSingleEntryBytes = MaxSingleEntryBytes
	}
	if l.MaxTotalUncompressedBytes == 0 {
		l.MaxTotalUncompressedBytes = MaxTotalUncompressByte
	}
	return l
}

// DefaultZipLimits returns the default OOXML zip safety limits.
func DefaultZipLimits() ZipLimits {
	return ZipLimits{
		MaxFiles:                  MaxZipFiles,
		MaxSingleEntryBytes:       MaxSingleEntryBytes,
		MaxTotalUncompressedBytes: MaxTotalUncompressByte,
	}
}

// SafeZip wraps a zip.Reader with zip-bomb limits and optional underlying file closer.
type SafeZip struct {
	Reader *zip.Reader
	files  map[string]*zip.File
	limits ZipLimits
	closer io.Closer
}

// Close releases the underlying file handle if opened from disk.
func (s *SafeZip) Close() error {
	if s == nil || s.closer == nil {
		return nil
	}
	err := s.closer.Close()
	s.closer = nil
	return err
}

// IsOLE2Header reports whether prefix begins with the OLE2 compound document magic header.
func IsOLE2Header(prefix []byte) bool {
	return len(prefix) >= len(ole2Magic) && bytes.Equal(prefix[:len(ole2Magic)], ole2Magic)
}

func OpenSafeZipFile(filePath string) (*SafeZip, error) {
	return OpenSafeZipFileWithLimits(filePath, DefaultZipLimits())
}

// OpenSafeZipFileWithLimits opens a .docx archive using seekable on-demand zip reads
// instead of loading the entire file into memory.
func OpenSafeZipFileWithLimits(filePath string, limits ZipLimits) (*SafeZip, error) {
	return OpenOOXMLZipFile(filePath, limits, "word/document.xml", ".docx")
}

// OpenOOXMLZipFile opens an arbitrary OOXML zip container (e.g., .docx or .xlsx) from disk
// using seekable on-demand reads and validates the required entry exists.
func OpenOOXMLZipFile(filePath string, limits ZipLimits, requiredEntry, kindLabel string) (*SafeZip, error) {
	limits = limits.withDefaults()
	f, err := pathutil.OpenSafe(filePath)
	if err != nil {
		return nil, fmt.Errorf("open %s file: %w", kindLabel, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat %s file: %w", kindLabel, err)
	}
	if info.Size() == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("empty %s file (0 bytes): %s", kindLabel, filePath)
	}
	var head [8]byte
	if n, _ := io.ReadFull(f, head[:]); n >= len(ole2Magic) && IsOLE2Header(head[:n]) {
		_ = f.Close()
		return nil, fmt.Errorf("file appears to be encrypted or legacy OLE2 binary format (not OOXML %s): %s", kindLabel, filePath)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("seek %s file: %w", kindLabel, err)
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("invalid %s zip archive: %w", kindLabel, err)
	}
	sz, err := indexSafeZip(zr, limits, requiredEntry, kindLabel)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	sz.closer = f
	return sz, nil
}

func OpenSafeZip(data []byte) (*SafeZip, error) {
	return OpenSafeZipWithLimits(data, DefaultZipLimits())
}

func OpenSafeZipWithLimits(data []byte, limits ZipLimits) (*SafeZip, error) {
	return OpenOOXMLZipBytes(data, limits, "word/document.xml", ".docx")
}

// OpenOOXMLZipBytes opens an in-memory OOXML zip container and validates the required entry exists.
func OpenOOXMLZipBytes(data []byte, limits ZipLimits, requiredEntry, kindLabel string) (*SafeZip, error) {
	limits = limits.withDefaults()
	if len(data) == 0 {
		return nil, fmt.Errorf("empty %s payload", kindLabel)
	}
	if IsOLE2Header(data) {
		return nil, fmt.Errorf("payload appears to be encrypted or legacy OLE2 binary format (not OOXML %s)", kindLabel)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("invalid %s zip archive: %w", kindLabel, err)
	}
	return indexSafeZip(zr, limits, requiredEntry, kindLabel)
}

func indexSafeZip(zr *zip.Reader, limits ZipLimits, requiredEntry, kindLabel string) (*SafeZip, error) {
	if len(zr.File) > limits.MaxFiles {
		return nil, fmt.Errorf("%s zip exceeds max entry count (%d > %d)", kindLabel, len(zr.File), limits.MaxFiles)
	}

	files := make(map[string]*zip.File, len(zr.File))
	var totalDeclared uint64
	for _, f := range zr.File {
		clean, err := sanitizeZipPath(f.Name)
		if err != nil {
			return nil, err
		}
		if f.UncompressedSize64 > uint64(limits.MaxSingleEntryBytes) {
			return nil, fmt.Errorf("zip entry %s exceeds single entry limit (%d > %d)", clean, f.UncompressedSize64, limits.MaxSingleEntryBytes)
		}
		totalDeclared += f.UncompressedSize64
		if totalDeclared > limits.MaxTotalUncompressedBytes {
			return nil, fmt.Errorf("%s zip exceeds total uncompressed size limit (%d > %d)", kindLabel, totalDeclared, limits.MaxTotalUncompressedBytes)
		}
		files[clean] = f
	}
	if requiredEntry != "" {
		if _, ok := files[path.Clean(requiredEntry)]; !ok {
			return nil, fmt.Errorf("not a valid %s file: missing %s", kindLabel, requiredEntry)
		}
	}
	return &SafeZip{Reader: zr, files: files, limits: limits}, nil
}

func sanitizeZipPath(name string) (string, error) {
	if strings.Contains(name, "\\") {
		name = strings.ReplaceAll(name, "\\", "/")
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("unsafe absolute zip entry path: %s", name)
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return "", fmt.Errorf("unsafe zip traversal path: %s", name)
	}
	return clean, nil
}

func (s *SafeZip) Has(entryPath string) bool {
	_, ok := s.files[path.Clean(entryPath)]
	return ok
}

func (s *SafeZip) ReadEntry(entryPath string) ([]byte, error) {
	limits := s.limits.withDefaults()
	f, ok := s.files[path.Clean(entryPath)]
	if !ok {
		return nil, fmt.Errorf("zip entry not found: %s", entryPath)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("open zip entry %s: %w", entryPath, err)
	}
	defer rc.Close()

	limited := io.LimitReader(rc, limits.MaxSingleEntryBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read zip entry %s: %w", entryPath, err)
	}
	if int64(len(data)) > limits.MaxSingleEntryBytes {
		return nil, fmt.Errorf("zip entry %s exceeded uncompressed byte limit", entryPath)
	}
	return data, nil
}

// OpenEntryStream opens an entry for streaming XML decoding, bounded by the single-entry limit.
func (s *SafeZip) OpenEntryStream(entryPath string) (io.ReadCloser, error) {
	limits := s.limits.withDefaults()
	f, ok := s.files[path.Clean(entryPath)]
	if !ok {
		return nil, fmt.Errorf("zip entry not found: %s", entryPath)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("open zip entry %s: %w", entryPath, err)
	}
	return &limitedReadCloser{
		Reader: io.LimitReader(rc, limits.MaxSingleEntryBytes+1),
		limit:  limits.MaxSingleEntryBytes,
		closer: rc,
	}, nil
}

type limitedReadCloser struct {
	io.Reader
	limit  int64
	read   int64
	closer io.Closer
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	n, err := l.Reader.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		return n, fmt.Errorf("zip entry exceeded uncompressed byte limit (%d)", l.limit)
	}
	return n, err
}

func (l *limitedReadCloser) Close() error {
	return l.closer.Close()
}
