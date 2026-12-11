package app

import (
	"context"
	"os"
	"path/filepath"

	"github.com/dellarb/mammothmail/internal/idgen"
	"github.com/dellarb/mammothmail/internal/model"
)

// PersistDraftAttachments writes each uploaded attachment to disk and records
// it against the draft. On any failure it removes the files and rows written
// during this call so a partial upload neither leaks storage nor leaves a
// corrupt draft.
func (s *Service) PersistDraftAttachments(ctx context.Context, p model.Principal, draftID string, atts []SendAttachment) ([]model.DraftAttachment, error) {
	out := make([]model.DraftAttachment, 0, len(atts))
	type persisted struct {
		rec  model.DraftAttachment
		path string
	}
	written := make([]persisted, 0, len(atts))
	cleanup := func() {
		for _, w := range written {
			if _, derr := s.Store.DeleteDraftAttachment(ctx, p, draftID, w.rec.ID); derr == nil {
				_ = os.Remove(w.path)
			}
		}
	}
	for _, a := range atts {
		rawPath := s.draftAttachmentPath()
		if err := os.MkdirAll(filepath.Dir(rawPath), 0o700); err != nil {
			cleanup()
			return nil, err
		}
		if err := os.WriteFile(rawPath, a.Content, 0o600); err != nil {
			cleanup()
			return nil, err
		}
		rel, _ := filepath.Rel(s.Config.DataDir, rawPath)
		rec, err := s.Store.AddDraftAttachment(ctx, p, draftID, model.DraftAttachment{Filename: a.Filename, ContentType: a.ContentType, Size: int64(len(a.Content)), RawPath: filepath.ToSlash(rel)})
		if err != nil {
			_ = os.Remove(rawPath)
			cleanup()
			return nil, err
		}
		written = append(written, persisted{rec: rec, path: rawPath})
		out = append(out, rec)
	}
	return out, nil
}

func (s *Service) draftAttachmentPath() string {
	id := idgen.New("dat")
	return filepath.Join(s.Config.DataDir, "drafts", id[4:6], id[6:8], id+".bin")
}
