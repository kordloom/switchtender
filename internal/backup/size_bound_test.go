package backup

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/kordloom/switchtender/internal/credential"
)

// TestABackupPastTheRestoreLimitIsRefusedByName pins both ends of the size bound. A restore stopped
// reading at the bound and failed on the cut-off contents with a JSON error, and the backup that
// produced it had been written without a word, so the failure surfaced only on the day it was needed.
// It lowers the package bound, so it runs serially: Go holds every parallel test until it ends.
//
//nolint:paralleltest // The bound is package state.
func TestABackupPastTheRestoreLimitIsRefusedByName(t *testing.T) {
	prior := maxPayloadBytes
	t.Cleanup(func() { maxPayloadBytes = prior })
	ctx := context.Background()
	sealer := credential.NewSealer("pass", "salt")
	src := freshStores()
	populate(t, ctx, src)

	var whole bytes.Buffer
	if _, err := Write(ctx, src, sealer, &whole); err != nil {
		t.Fatalf("Write() under the real bound error = %v", err)
	}

	maxPayloadBytes = 64
	var refused bytes.Buffer
	if _, err := Write(ctx, src, sealer, &refused); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Write() past the bound error = %v, want ErrTooLarge", err)
	}
	if refused.Len() != 0 {
		t.Errorf("Write() past the bound wrote %d bytes, want none", refused.Len())
	}

	dst := freshStores()
	if _, err := Read(ctx, dst, sealer, &whole); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Read() past the bound error = %v, want ErrTooLarge", err)
	}
	if users, _ := dst.Users.List(ctx); len(users) != 0 {
		t.Errorf("Read() past the bound restored %d accounts, want none", len(users))
	}
}
