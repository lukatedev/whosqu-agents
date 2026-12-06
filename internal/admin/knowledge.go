package admin

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	maxKBUploadBytes = 5 << 20
	maxKBUploadBody  = ((maxKBUploadBytes+2)/3)*4 + (16 << 10)
)

func (s *Server) knowledgeBase(r *http.Request) (*rag.DB, []core.Profile, func(), error) {
	if s.opts.Engine == nil {
		return nil, nil, nil, engine.ErrKBUnavailable
	}
	kb, owners, release, err := s.opts.Engine.KnowledgeBase(r.Context(), core.TenantID(r.PathValue("agent")))
	if err != nil {
		return nil, nil, nil, err
	}
	if len(owners) == 0 {
		release()
		return nil, nil, nil, errStatus(http.StatusForbidden, "knowledge base operations require an owner profile")
	}
	return kb, owners, release, nil
}

func kbOperator(r *http.Request, profile core.Profile) core.Identity {
	return core.Identity{
		Tenant: profile.TenantID, Profile: profile.ID, ProfileKind: profile.Kind,
		Principal: core.PrincipalID("admin:" + principalFrom(r).TokenID),
		Trust:     core.TrustOwner, Origin: core.OriginAdmin,
	}
}

func (s *Server) handleListKB(r *http.Request) (any, error) {
	kb, owners, release, err := s.knowledgeBase(r)
	if err != nil {
		return nil, err
	}
	defer release()
	documents := []rag.Document{}
	seen := map[string]bool{}
	for _, owner := range owners {
		docs, err := kb.Documents(r.Context(), kbOperator(r, owner))
		if err != nil {
			return nil, err
		}
		for _, doc := range docs {
			if !seen[doc.ID] {
				documents = append(documents, doc)
				seen[doc.ID] = true
			}
		}
	}
	return map[string]any{"documents": documents}, nil
}

func (s *Server) handleIngestKB(r *http.Request) (any, error) {
	kb, owners, release, err := s.knowledgeBase(r)
	if err != nil {
		return nil, err
	}
	defer release()
	seen := map[string]bool{}
	documents := []rag.Document{}
	var failures []error
	for _, owner := range owners {
		var collections []string
		for _, collection := range owner.Collections {
			if !seen[collection] {
				collections = append(collections, collection)
				seen[collection] = true
			}
		}
		if len(collections) == 0 {
			continue
		}
		docs, err := kb.IngestInbox(r.Context(), kbOperator(r, owner), collections...)
		documents = append(documents, docs...)
		if err != nil {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	return map[string]any{"documents": documents}, nil
}

func validKBFileName(name string) bool {
	if !filepath.IsLocal(name) || filepath.Base(name) != name ||
		len(name) > 255 || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".csv", ".html", ".htm", ".pdf", ".docx", ".xlsx", ".pptx":
		return true
	default:
		return false
	}
}

func (s *Server) handleUploadKB(r *http.Request) (any, error) {
	var body struct {
		Collection string `json:"collection"`
		Filename   string `json:"filename"`
		FileName   string `json:"file_name"`
		Content    string `json:"content"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Filename == "" {
		body.Filename = body.FileName
	}
	if body.FileName != "" && body.Filename != body.FileName {
		return nil, errStatus(http.StatusBadRequest, "conflicting file names")
	}
	if !config.ValidID(body.Collection) || !validKBFileName(body.Filename) || len(body.Content) == 0 {
		return nil, errStatus(http.StatusBadRequest, "invalid collection, file name or empty file")
	}
	content, err := base64.StdEncoding.DecodeString(body.Content)
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, "content must be base64")
	}
	if len(content) == 0 {
		return nil, errStatus(http.StatusBadRequest, "file is empty")
	}
	if len(content) > maxKBUploadBytes {
		return nil, errStatus(http.StatusRequestEntityTooLarge, "file exceeds 5 MiB")
	}
	kb, owners, release, err := s.knowledgeBase(r)
	if err != nil {
		return nil, err
	}
	defer release()
	idx := slices.IndexFunc(owners, func(p core.Profile) bool { return slices.Contains(p.Collections, body.Collection) })
	if idx == -1 {
		return nil, errStatus(http.StatusBadRequest, "collection is not configured for an owner profile")
	}
	owner := owners[idx]
	root, err := s.opts.Home.OpenTenantRoot(owner.TenantID)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := filepath.Join("inbox", "kb", body.Collection)
	for _, part := range []string{"inbox", filepath.Join("inbox", "kb"), dir} {
		if err := root.Mkdir(part, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, err := root.Lstat(part)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errStatus(http.StatusBadRequest, "invalid inbox directory")
		}
	}
	inbox, err := root.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer inbox.Close()
	if err := publishKnowledgeUpload(inbox, body.Filename, content); err != nil {
		return nil, err
	}
	path := filepath.Join("kb", body.Collection, body.Filename)
	doc, err := kb.Ingest(r.Context(), kbOperator(r, owner), rag.IngestRequest{
		Collection: body.Collection, Path: path, AIAssisted: true,
	})
	if err != nil {
		// Keep the upload for an explicit retry after a transient backend error.
		return nil, err
	}
	return doc, nil
}

func publishKnowledgeUpload(dir *os.Root, name string, content []byte) error {
	temp := ".upload-" + rand.Text()
	file, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create knowledge upload: %w", err)
	}
	defer dir.Remove(temp)
	_, writeErr := file.Write(content)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := dir.Link(temp, name); errors.Is(err, fs.ErrExist) {
		return errStatus(http.StatusConflict, "file already exists in inbox")
	} else {
		return err
	}
}

func (s *Server) handleDeleteKB(r *http.Request) (any, error) {
	kb, owners, release, err := s.knowledgeBase(r)
	if err != nil {
		return nil, err
	}
	defer release()
	for _, owner := range owners {
		err := kb.Delete(r.Context(), kbOperator(r, owner), r.PathValue("document"))
		if errors.Is(err, rag.ErrForbidden) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	}
	return nil, core.ErrNotFound
}
