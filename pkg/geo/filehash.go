package geo

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
)

// FileSHA256 returns the hex SHA-256 of the file at path (#2679).
//
// It identifies the bytes the gateway is serving lookups from: logged whenever a database is
// opened, compared on SIGHUP to tell a refreshed file from an unchanged one, and matched by the
// refresh script against the digest it recorded at install. Content, not inode or mtime, so a
// `touch` or a copy of identical bytes is not a change.
func FileSHA256(path string) (string, error) {
	// Cleaned rather than suppressed: an operator-configured path, read only, and the nolint
	// ratchet counts every suppression.
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
