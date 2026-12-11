package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadImageAttachmentsAndClearErrors(t *testing.T) {
	ctx, dir := newTestCtx(t)

	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	jpgBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}

	pngPath := filepath.Join(dir, "shot.png")
	jpgPath := filepath.Join(dir, "shot.jpg")
	if err := os.WriteFile(pngPath, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jpgPath, jpgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. SupportsImages == true attaches PNG and JPEG with proper MIME types.
	ctx.SupportsImages = true
	resPNG := run(t, ctx, "read", `{"path":"shot.png"}`)
	if resPNG.IsErr {
		t.Fatalf("read PNG with SupportsImages=true failed: %s", resPNG.Output)
	}
	if len(resPNG.Attachments) != 1 || resPNG.Attachments[0].Mime != "image/png" {
		t.Fatalf("PNG attachments = %+v, want 1 image/png", resPNG.Attachments)
	}

	resJPG := run(t, ctx, "read", `{"path":"shot.jpg"}`)
	if resJPG.IsErr {
		t.Fatalf("read JPEG with SupportsImages=true failed: %s", resJPG.Output)
	}
	if len(resJPG.Attachments) != 1 || resJPG.Attachments[0].Mime != "image/jpeg" {
		t.Fatalf("JPEG attachments = %+v, want 1 image/jpeg", resJPG.Attachments)
	}

	// 2. SupportsImages == false returns clear disabled message (no misleading "binary ... refusing to render as text").
	ctx.SupportsImages = false
	resDisabled := run(t, ctx, "read", `{"path":"shot.png"}`)
	if !resDisabled.IsErr {
		t.Fatalf("expected error when SupportsImages=false, got: %+v", resDisabled)
	}
	if !strings.Contains(resDisabled.Output, "image input is disabled") || !strings.Contains(resDisabled.Output, "do not retry by converting image formats") {
		t.Fatalf("unexpected disabled image error: %q", resDisabled.Output)
	}

	// 3. Oversized image (>10 MiB) with SupportsImages=true returns clear size limit message.
	ctx.SupportsImages = true
	bigPath := filepath.Join(dir, "huge.png")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(pngBytes); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Truncate(10*1024*1024 + 64); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	resBig := run(t, ctx, "read", `{"path":"huge.png"}`)
	if !resBig.IsErr {
		t.Fatalf("expected error for >10 MiB PNG, got: %+v", resBig)
	}
	if !strings.Contains(resBig.Output, "10 MiB") || !strings.Contains(resBig.Output, "resize or downscale") {
		t.Fatalf("unexpected oversized image error: %q", resBig.Output)
	}
}
