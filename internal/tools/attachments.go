package tools

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/affer-dev/affer/internal/paths"
	"github.com/affer-dev/affer/internal/schema"
)

const maxAttachmentBytes = 10 * 1024 * 1024

// AttachmentPaths recognizes explicit @file references outside fenced code.
// Quoted paths support spaces; email addresses and ordinary prose are ignored.
func AttachmentPaths(text string) []string {
	var out []string
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		runes := []rune(line)
		for i := 0; i < len(runes); i++ {
			if runes[i] != '@' || i > 0 && !unicode.IsSpace(runes[i-1]) {
				continue
			}
			i++
			if i == len(runes) {
				break
			}
			quote := rune(0)
			if runes[i] == '"' || runes[i] == '\'' {
				quote = runes[i]
				i++
			}
			start := i
			for i < len(runes) && (quote != 0 && runes[i] != quote || quote == 0 && !unicode.IsSpace(runes[i])) {
				i++
			}
			path := strings.TrimRight(string(runes[start:i]), ",;")
			if path != "" {
				out = append(out, path)
			}
		}
	}
	return out
}

// ResolveAttachmentOptions controls attachment permission and immutable storage.
type ResolveAttachmentOptions struct {
	CanRead      func(string) bool
	AllowOutside func(string) bool
	BlobDir      string
	// TrackBlob is called when a mutable source image is copied to immutable storage.
	TrackBlob func(string)
	// Ephemeral copies use unique session-owned files rather than shared
	// content-addressed blobs, so cleanup cannot delete durable attachments.
	Ephemeral bool
}

// ResolveAttachmentsWithOptions reads only explicitly selected files, bounds their size,
func ResolveAttachmentsWithOptions(root, prompt string, explicit []string, opts ResolveAttachmentOptions) ([]schema.AttachmentData, error) {
	canRead := opts.CanRead
	rawPaths := append(append([]string(nil), explicit...), AttachmentPaths(prompt)...)
	var out []schema.AttachmentData
	seen := map[string]bool{}
	for _, raw := range rawPaths {
		path := raw
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		path = filepath.Clean(path)
		if seen[path] {
			continue
		}
		seen[path] = true
		explicitlySelected := false
		for _, p := range explicit {
			if p == raw {
				explicitlySelected = true
				break
			}
		}
		if !explicitlySelected && !pathWithinRoot(root, path) {
			allowed := false
			if opts.AllowOutside != nil && opts.AllowOutside(path) {
				allowed = true
			}
			if !allowed {
				return nil, fmt.Errorf("attachment %q is outside the workspace; pass it explicitly or add its directory", raw)
			}
		}
		info, err := os.Stat(path)
		if err != nil {
			required := explicitlySelected
			if !required && !strings.ContainsAny(raw, "./\\") {
				continue
			}
			return nil, fmt.Errorf("attachment %q: %w", raw, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("attachment %q is not a regular file", raw)
		}
		if canRead != nil && !canRead(path) {
			return nil, fmt.Errorf("attachment %q is blocked by a read rule", raw)
		}
		if info.Size() > maxAttachmentBytes {
			return nil, fmt.Errorf("attachment %q exceeds 10 MiB", raw)
		}
		if len(out) >= 10 {
			return nil, fmt.Errorf("at most 10 attachments may be submitted at once")
		}
		data, err := readBoundedAttachment(path, raw)
		if err != nil {
			return nil, err
		}
		attachment := schema.AttachmentData{Path: path}
		if kind := imageKind(data); kind != "" {
			attachment.Mime = "image/" + strings.ToLower(kind)
			if kind == "JPEG" {
				attachment.Mime = "image/jpeg"
			}
			blobDir := opts.BlobDir
			if blobDir == "" {
				blobDir = filepath.Join(paths.DataDir(), "attachments")
			}
			stored := attachmentBlobPath(blobDir, data, attachment.Mime)
			if filepath.Clean(path) != filepath.Clean(stored) {
				var err error
				if opts.Ephemeral {
					stored, err = StoreAttachmentCopy(data, attachment.Mime, blobDir)
				} else {
					stored, err = persistAttachmentBlob(data, attachment.Mime, blobDir)
				}
				if err != nil {
					return nil, fmt.Errorf("attachment %q: persist immutable copy: %w", raw, err)
				}
				if opts.TrackBlob != nil {
					opts.TrackBlob(stored)
				}
			}
			attachment.Path = stored
		} else {
			text, err := DecodeText(data)
			if err != nil {
				return nil, fmt.Errorf("attachment %q: %w", raw, err)
			}
			attachment.Mime = "text/plain"
			attachment.Text = utf8Prefix(text, 32*1024)
			if len(attachment.Text) < len(text) {
				attachment.Text += "\n[Attachment excerpt shortened; use read with offset/limit for the rest.]"
			}
		}
		out = append(out, attachment)
	}
	return out, nil
}

func readBoundedAttachment(path, raw string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAttachmentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAttachmentBytes {
		return nil, fmt.Errorf("attachment %q exceeds 10 MiB", raw)
	}
	return data, nil
}

func normalizeDriveLetter(p string) string {
	if len(p) >= 2 && p[1] == ':' && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) {
		return strings.ToLower(p[:1]) + p[1:]
	}
	return p
}

func pathWithinRoot(root, path string) bool {
	root = normalizeDriveLetter(paths.CanonicalPath(root))
	path = normalizeDriveLetter(paths.CanonicalPath(path))
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// StoreAttachmentBlob writes image bytes into content-addressed immutable storage.
func StoreAttachmentBlob(data []byte, mime, blobDir string) (string, error) {
	return persistAttachmentBlob(data, mime, blobDir)
}

func attachmentExt(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".bin"
	}
}

func attachmentBlobPath(blobDir string, data []byte, mime string) string {
	sum := sha256.Sum256(data)
	return filepath.Join(blobDir, fmt.Sprintf("%x%s", sum[:], attachmentExt(mime)))
}

// StoreAttachmentCopy writes image bytes to a unique private file. Ephemeral
// sessions own these copies individually, unlike shared content-addressed blobs.
func StoreAttachmentCopy(data []byte, mime, blobDir string) (string, error) {
	dir := blobDir
	if dir == "" {
		dir = filepath.Join(paths.DataDir(), "attachments")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "ephemeral-*"+attachmentExt(mime))
	if err != nil {
		return "", err
	}
	path := file.Name()
	defer func() {
		if path != "" {
			_ = os.Remove(path)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return "", err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	out := path
	path = ""
	return out, nil
}

func persistAttachmentBlob(data []byte, mime, blobDir string) (string, error) {
	dir := blobDir
	if dir == "" {
		dir = filepath.Join(paths.DataDir(), "attachments")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := attachmentBlobPath(dir, data, mime)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	tmp, err := os.CreateTemp(dir, ".blob-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if _, statErr := os.Stat(path); statErr == nil {
			return path, nil
		}
		return "", err
	}
	return path, nil
}
