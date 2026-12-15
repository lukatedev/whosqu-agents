package rag

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/memory/hybrid"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	maxFile        = brainclient.MaxBytes
	defaultTokens  = 3000 // retrieved text per search
	maxCases       = 60
	casesRetrieval = 5
)

// Brain is the part of the brain that the knowledge base uses.
type Brain interface {
	Parse(ctx context.Context, req brainclient.ParseRequest) (brainclient.ParseResponse, error)
	Chunk(ctx context.Context, req brainclient.ChunkRequest) ([]brainclient.Chunk, error)
	Setup(ctx context.Context, req brainclient.SetupRequest) (brainclient.SetupResponse, error)
	Eval(ctx context.Context, req brainclient.EvalRequest) (brainclient.EvalResponse, error)
	ChatImport(ctx context.Context, req brainclient.ChatImportRequest) (brainclient.ChatImportResponse, error)
}

// Quota is the plan of the agent as the knowledge base sees it.
type Quota interface {
	// CheckDocument refuses a file of fileBytes when documents or file size are over the limit.
	CheckDocument(ctx context.Context, id core.Identity, fileBytes int64) error
	// CheckDocumentIn and CheckFragmentsIn are asked inside the transaction that
	// adds the document, so that ingestions at the same time cannot all pass the
	// limits.
	CheckDocumentIn(ctx context.Context, q *sql.Tx, id core.Identity, fileBytes int64) error
	CheckFragmentsIn(ctx context.Context, q *sql.Tx, id core.Identity, adding int) error
}

// Config configures the knowledge base of one agent.
type Config struct {
	DB       *sql.DB // agent.db of this agent
	Tenant   core.TenantID
	Dir      string // agent directory; files come from its inbox/
	Profiles map[core.ProfileID]core.Profile
	Brain    Brain
	// Embedder may be nil: search then needs every word of the query.
	Embedder hybrid.Embedder
	// NewEmbedder builds the embedder of another model, for Reindex.
	NewEmbedder func(model string) (hybrid.Embedder, error)
	// Quota, when set, limits what an ingestion may add (the plan of the agent).
	Quota     Quota
	Tokens    int     // cap of the text one search returns; default 3000
	Threshold float64 // zero means the default of the model
	Now       func() time.Time
}

// DB is the Index of one agent.
type DB struct {
	cfg    Config
	mu     sync.RWMutex // guards cfg.Embedder
	writes sync.Mutex   // serializes ingestion and model changes
}

var _ Index = (*DB)(nil)

// New returns the knowledge base of an agent. Call SyncACL before using it.
func New(c Config) (*DB, error) {
	if c.DB == nil || !core.ValidTenantID(c.Tenant) || c.Brain == nil || !filepath.IsAbs(c.Dir) {
		return nil, errors.New("rag: database, agent, brain and an absolute agent directory are required")
	}
	if c.Tokens <= 0 {
		c.Tokens = defaultTokens
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	c.Profiles = maps.Clone(c.Profiles)
	for key, p := range c.Profiles {
		if key != p.ID || !core.ValidTenantID(core.TenantID(key)) || p.TenantID != c.Tenant || !p.Kind.Valid() {
			return nil, ErrInvalid
		}
		p.Collections = slices.Clone(p.Collections)
		c.Profiles[key] = p
	}
	return &DB{cfg: c}, nil
}

func (s *DB) embedder() hybrid.Embedder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Embedder
}

func (s *DB) model() string {
	if e := s.embedder(); e != nil {
		return e.Model()
	}
	return ""
}

func (s *DB) check(id core.Identity) (core.Profile, error) {
	p, ok := s.cfg.Profiles[id.Profile]
	if !ok || !id.Valid() || p.Kind != id.ProfileKind || id.Tenant != s.cfg.Tenant || p.TenantID != s.cfg.Tenant {
		return p, fmt.Errorf("%w: unknown identity", ErrForbidden)
	}
	return p, nil
}

// operator guards the actions that change the knowledge base.
func (s *DB) operator(id core.Identity) error {
	p, err := s.check(id)
	if err != nil || p.Kind != core.ProfileOwner || id.EffectiveTrust() < core.TrustOwner {
		return fmt.Errorf("%w: an operator action", ErrForbidden)
	}
	return nil
}

func newID(prefix string) string { return prefix + "_" + strings.ToLower(rand.Text()) }

// SyncACL makes the collection access lists equal to the configuration, creating
// the collections the profiles name.
func (s *DB) SyncACL(ctx context.Context) error {
	s.writes.Lock()
	defer s.writes.Unlock()
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("rag: acl: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM kb_acl"); err != nil {
		return fmt.Errorf("rag: acl: %w", err)
	}
	for _, p := range s.cfg.Profiles {
		for _, name := range p.Collections {
			if err := s.collection(ctx, tx, name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO kb_acl (collection_id, profile_id) SELECT id, ? FROM kb_collections WHERE name = ?",
				string(p.ID), name); err != nil {
				return fmt.Errorf("rag: acl: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("rag: acl: %w", err)
	}
	return nil
}

func (s *DB) collection(ctx context.Context, x hybrid.Execer, name string) error {
	if !core.ValidTenantID(core.TenantID(name)) {
		return fmt.Errorf("%w: collection names use lowercase letters, digits and hyphens", ErrInvalid)
	}
	_, err := x.ExecContext(ctx, "INSERT OR IGNORE INTO kb_collections (id, name, embed_model, created_at) VALUES (?, ?, ?, ?)",
		newID("col"), name, s.model(), s.cfg.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("rag: collection: %w", err)
	}
	return nil
}

func (s *DB) inbox() string { return filepath.Join(s.cfg.Dir, "inbox") }

// file opens every component without following symlinks. Go hashes the exact
// bytes it hands to the isolated worker.
func file(root, rel string) ([]byte, string, error) {
	if !filepath.IsLocal(rel) {
		return nil, "", ErrInvalid
	}
	dir, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	defer func() { unix.Close(dir) }()
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		if i+1 < len(parts) {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(dir, part, flags, 0)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if i+1 < len(parts) {
			unix.Close(dir)
			dir = next
			continue
		}
		f := os.NewFile(uintptr(next), part)
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxFile {
			return nil, "", fmt.Errorf("%w: expected regular file of at most 10 MiB", ErrInvalid)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
		if err != nil {
			return nil, "", fmt.Errorf("rag: read: %w", err)
		}
		if len(data) > maxFile {
			return nil, "", fmt.Errorf("%w: file exceeds 10 MiB", ErrInvalid)
		}
		sum := sha256.Sum256(data)
		return data, hex.EncodeToString(sum[:]), nil
	}
	return nil, "", ErrInvalid
}

func (s *DB) allowedCollection(ctx context.Context, id core.Identity, collection string) error {
	p := s.cfg.Profiles[id.Profile]
	if !slices.Contains(p.Collections, collection) {
		return ErrForbidden
	}
	var allowed bool
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM kb_collections c
		JOIN kb_acl a ON a.collection_id = c.id WHERE c.name = ? AND a.profile_id = ?)`, collection, id.Profile).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

// chunkTokens keeps chunks within the input limit of the model.
func chunkTokens(model string) int {
	if strings.Contains(model, "nomic") {
		return 200
	}
	return 400
}

// report is stored with every AI assisted document.
type report struct {
	Strategy  string   `json:"strategy,omitempty"`
	Chunks    int      `json:"chunks"`
	Cases     int      `json:"cases,omitempty"`
	Recall    float64  `json:"recall"`
	Rejection float64  `json:"rejection"`
	Passed    bool     `json:"passed"`
	Failed    []string `json:"failed_questions,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Ingest implements Index. The same content in a collection is ingested once; a
// draft or failed document is rebuilt. With AI assistance the document stays a
// draft unless its generated tests pass.
func (s *DB) Ingest(ctx context.Context, id core.Identity, req IngestRequest) (Document, error) {
	var doc Document
	if err := s.operator(id); err != nil {
		return doc, err
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	if err := s.allowedCollection(ctx, id, req.Collection); err != nil {
		return doc, err
	}
	path := req.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.inbox(), path)
	}
	rel, err := filepath.Rel(s.inbox(), filepath.Clean(path))
	if err != nil || !filepath.IsLocal(rel) {
		return doc, fmt.Errorf("%w: the file must be inside the agent inbox", ErrInvalid)
	}
	data, sum, err := file(s.cfg.Dir, filepath.Join("inbox", rel))
	if err != nil {
		return doc, err
	}
	fileSize := int64(len(data))
	old, err := s.document(ctx, "d.sha256 = ? AND c.name = ?", sum, req.Collection)
	switch {
	case err == nil && (old.Status == StatusReady || old.Status == StatusDisabled):
		return old, nil
	case err == nil: // replace an earlier draft or failed indexing attempt
	case !errors.Is(err, ErrNotFound):
		return doc, err
	}
	if s.cfg.Quota != nil {
		if err := s.cfg.Quota.CheckDocument(ctx, id, fileSize); err != nil {
			return doc, err
		}
	}
	call := brainclient.Call{Identity: id}
	parsed, err := s.cfg.Brain.Parse(ctx, brainclient.ParseRequest{
		Call: call, Path: filepath.Base(rel), Data: data, MIME: req.MIME,
	})
	if err != nil {
		return doc, fmt.Errorf("rag: parse: %w", err)
	}
	if len(parsed.Markdown) > maxFile {
		return doc, fmt.Errorf("%w: parsed text exceeds 10 MiB", ErrInvalid)
	}
	var setup brainclient.SetupResponse
	size := chunkTokens(s.model())
	if req.AIAssisted {
		setup, err = s.cfg.Brain.Setup(ctx, brainclient.SetupRequest{Call: call, Markdown: parsed.Markdown, MaxTokens: size})
	} else {
		setup.Strategy = "heading"
		setup.Chunks, err = s.cfg.Brain.Chunk(ctx, brainclient.ChunkRequest{Call: call, Markdown: parsed.Markdown, Strategy: setup.Strategy, MaxTokens: size})
	}
	if err != nil {
		return doc, fmt.Errorf("rag: chunk: %w", err)
	}
	if len(setup.Chunks) == 0 {
		return doc, fmt.Errorf("%w: the document has no text", ErrInvalid)
	}
	doc = Document{ID: newID("doc"), Collection: req.Collection, Title: parsed.Title, SHA256: sum, Status: StatusDraft}
	docs, err := s.insert(ctx, id, doc, old.ID, rel, req.MIME, setup.Chunks, fileSize)
	if err != nil {
		return doc, err
	}
	rep := report{Strategy: setup.Strategy, Chunks: len(docs)}
	// finish records the outcome even if the caller gave up.
	finish := func(status Status, cause error) (Document, error) {
		doc.Status = status
		if cause != nil {
			rep.Error = cause.Error()
		}
		b, _ := json.Marshal(rep) // plain fields
		doc.Report = string(b)
		_, err := s.cfg.DB.ExecContext(context.WithoutCancel(ctx), "UPDATE kb_documents SET status = ?, report_json = ?, updated_at = ? WHERE id = ?",
			status, doc.Report, s.cfg.Now().UnixMilli(), doc.ID)
		if err != nil {
			return doc, fmt.Errorf("rag: status: %w", err)
		}
		return doc, cause
	}
	if e := s.embedder(); e != nil {
		vectors, err := hybrid.Vectors(ctx, e, id, docs)
		if err != nil {
			return finish(StatusFailed, fmt.Errorf("rag: %w", err))
		}
		for i, d := range docs {
			if err := put(ctx, s.cfg.DB, e.Model(), d, vectors[i]); err != nil {
				return finish(StatusFailed, err)
			}
		}
	}
	if !req.AIAssisted {
		rep.Passed = true
		return finish(StatusReady, nil)
	}
	cases := setup.Cases[:min(len(setup.Cases), maxCases)]
	rep.Cases = len(cases)
	results := make([][]int, len(cases))
	for i, c := range cases {
		if results[i], err = s.retrieve(ctx, id, doc.ID, c.Question); err != nil {
			return finish(StatusDraft, err)
		}
		if (c.ExpectedOrdinal < 0 && len(results[i]) > 0) || (c.ExpectedOrdinal >= 0 && !slices.Contains(results[i], c.ExpectedOrdinal)) {
			rep.Failed = append(rep.Failed, c.Question)
		}
	}
	score, err := s.cfg.Brain.Eval(ctx, brainclient.EvalRequest{Call: call, Cases: cases, Results: results})
	if err != nil {
		return finish(StatusDraft, fmt.Errorf("rag: eval: %w", err))
	}
	rep.Recall, rep.Rejection, rep.Passed = score.Recall, score.Rejection, score.Passed
	if score.Passed {
		return finish(StatusReady, nil)
	}
	return finish(StatusDraft, nil)
}

// retrieve returns the ordinals of one document that answer a test question.
func (s *DB) retrieve(ctx context.Context, id core.Identity, docID, question string) ([]int, error) {
	e := s.embedder()
	model := ""
	if e != nil {
		model = e.Model()
	}
	hits, err := hybrid.Search(ctx, s.cfg.DB,
		hybrid.Source{Kind: "chunk", FTS: "kb_chunks_fts", From: "kb_chunks t", Where: "t.document_id = ?", Args: []any{docID}},
		hybrid.Query{Text: question, Model: model, Vector: hybrid.QueryVector(ctx, e, id, question), Threshold: s.cfg.Threshold, Limit: casesRetrieval})
	if err != nil {
		return nil, fmt.Errorf("rag: eval search: %w", err)
	}
	out := []int{}
	for _, h := range hits {
		var n int
		if err := s.cfg.DB.QueryRowContext(ctx, "SELECT ordinal FROM kb_chunks WHERE id = ?", h.ID).Scan(&n); err != nil {
			return nil, fmt.Errorf("rag: eval search: %w", err)
		}
		out = append(out, n)
	}
	return out, nil
}

func put(ctx context.Context, x hybrid.Execer, model string, d hybrid.Doc, v []float32) error {
	return hybrid.Put(ctx, x, "chunk", d.Ref, model, v, "SELECT 1 FROM kb_chunks WHERE id = ?", d.Ref)
}

func (s *DB) insert(ctx context.Context, id core.Identity, doc Document, previousID, path, mime string, chunks []brainclient.Chunk, fileSize int64) ([]hybrid.Doc, error) {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("rag: insert: %w", err)
	}
	defer tx.Rollback()
	if previousID != "" {
		if err := deleteDocument(ctx, tx, id, previousID); err != nil {
			return nil, err
		}
	}
	if s.cfg.Quota != nil {
		err := s.cfg.Quota.CheckDocumentIn(ctx, tx, id, fileSize)
		if err == nil {
			err = s.cfg.Quota.CheckFragmentsIn(ctx, tx, id, len(chunks))
		}
		if err != nil {
			return nil, err
		}
	}
	now := s.cfg.Now().UnixMilli()
	// Document content is third-party text: it stays untrusted.
	res, err := tx.ExecContext(ctx, `INSERT INTO kb_documents (id, collection_id, title, path, mime, sha256, status, provenance, created_at, updated_at)
		SELECT ?, id, ?, ?, ?, ?, 'draft', 'untrusted', ?, ? FROM kb_collections c WHERE name = ? AND EXISTS (SELECT 1 FROM kb_acl a WHERE a.collection_id = c.id AND a.profile_id = ?)`,
		doc.ID, doc.Title, path, mime, doc.SHA256, now, now, doc.Collection, id.Profile)
	if err != nil {
		return nil, fmt.Errorf("rag: insert: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, errors.Join(err, ErrForbidden)
	}
	var out []hybrid.Doc
	var textBytes int
	for i, c := range chunks {
		textBytes += len(c.Text)
		if textBytes > maxFile || strings.TrimSpace(c.Text) == "" || c.Ordinal != i {
			return nil, fmt.Errorf("%w: chunks must be non empty and numbered in order", ErrInvalid)
		}
		meta, err := json.Marshal(c.Meta)
		if err != nil || c.Meta == nil {
			meta = []byte("{}")
		}
		id := newID("chk")
		if _, err := tx.ExecContext(ctx, "INSERT INTO kb_chunks (id, document_id, ordinal, text, meta_json, tokens) VALUES (?, ?, ?, ?, ?, ?)",
			id, doc.ID, c.Ordinal, c.Text, string(meta), (len(c.Text)+2)/3); err != nil {
			return nil, fmt.Errorf("rag: insert: %w", err)
		}
		out = append(out, hybrid.Doc{Ref: id, Text: c.Text})
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("rag: insert: %w", err)
	}
	return out, nil
}

// IngestInbox ingests, with AI assistance, every file under
// inbox/kb/<collection>/. When collections are given, only those are scanned.
// A failed file does not stop the others.
func (s *DB) IngestInbox(ctx context.Context, id core.Identity, collections ...string) ([]Document, error) {
	if err := s.operator(id); err != nil {
		return nil, err
	}
	var out []Document
	var failed []error
	root := filepath.Join(s.inbox(), "kb")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || strings.HasPrefix(d.Name(), ".") {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, _ := filepath.Rel(root, path) // path is under root
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 2 || (len(collections) > 0 && !slices.Contains(collections, parts[0])) {
			return nil
		}
		doc, err := s.Ingest(ctx, id, IngestRequest{Collection: parts[0], Path: path, AIAssisted: true})
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", rel, err))
		}
		if doc.ID != "" {
			out = append(out, doc)
		}
		return ctx.Err()
	})
	return out, errors.Join(append(failed, err)...)
}

const documents = `SELECT d.id, c.name, d.title, d.sha256, d.status, IFNULL(json_extract(d.meta_json, '$.source'), ''), IFNULL(d.report_json, '')
	FROM kb_documents d JOIN kb_collections c ON c.id = d.collection_id`

func (s *DB) document(ctx context.Context, where string, args ...any) (Document, error) {
	var d Document
	err := s.cfg.DB.QueryRowContext(ctx, documents+" WHERE "+where, args...).
		Scan(&d.ID, &d.Collection, &d.Title, &d.SHA256, &d.Status, &d.Source, &d.Report)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, fmt.Errorf("rag: document: %w", err)
	}
	return d, nil
}

// Documents lists every document, for the operator.
func (s *DB) Documents(ctx context.Context, id core.Identity) ([]Document, error) {
	if err := s.operator(id); err != nil {
		return nil, err
	}
	where, args := collectionACL(s.cfg.Profiles[id.Profile])
	rows, err := s.cfg.DB.QueryContext(ctx, documents+" WHERE "+where+" ORDER BY c.name, d.title, d.id", args...)
	if err != nil {
		return nil, fmt.Errorf("rag: documents: %w", err)
	}
	defer rows.Close()
	var out []Document
	for rows.Next() {
		var d Document
		if err := rows.Scan(&d.ID, &d.Collection, &d.Title, &d.SHA256, &d.Status, &d.Source, &d.Report); err != nil {
			return nil, fmt.Errorf("rag: documents: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// collectionACL checks the access list table and the profile configuration.
func collectionACL(p core.Profile) (string, []any) {
	if len(p.Collections) == 0 {
		return "0", nil
	}
	args := []any{string(p.ID)}
	marks := make([]string, len(p.Collections))
	for i, c := range p.Collections {
		marks[i] = "?"
		args = append(args, c)
	}
	return `EXISTS (SELECT 1 FROM kb_acl a WHERE a.collection_id = c.id AND a.profile_id = ?)
		AND c.name IN (` + strings.Join(marks, ",") + ")", args
}

func readable(p core.Profile) (string, []any) {
	where, args := collectionACL(p)
	return `t.document_id IN (SELECT d.id FROM kb_documents d JOIN kb_collections c ON c.id = d.collection_id
		WHERE d.status = 'ready' AND (` + where + "))", args
}

// Search implements Index. The returned text stays within the token cap.
func (s *DB) Search(ctx context.Context, id core.Identity, query string, limit int) ([]Hit, error) {
	p, err := s.check(id)
	if err != nil {
		return nil, err
	}
	if len(p.Collections) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	where, args := readable(p)
	e := s.embedder()
	model := ""
	if e != nil {
		model = e.Model()
	}
	src := hybrid.Source{Kind: "chunk", FTS: "kb_chunks_fts", From: "kb_chunks t", Where: where, Args: args}
	found, err := hybrid.KeywordHit(ctx, s.cfg.DB, src, query)
	if err != nil {
		return nil, fmt.Errorf("rag: search: %w", err)
	}
	// Embedding the query costs a model call, so it waits until keywords fail.
	var vector []float32
	if !found {
		vector = hybrid.QueryVector(ctx, e, id, query)
	}
	hits, err := hybrid.Search(ctx, s.cfg.DB, src,
		hybrid.Query{Text: query, Model: model, Vector: vector, Threshold: s.cfg.Threshold, Limit: min(limit, 20)})
	if err != nil {
		return nil, fmt.Errorf("rag: search: %w", err)
	}
	var out []Hit
	left := s.cfg.Tokens
	for _, h := range hits {
		hit, err := s.Read(ctx, id, h.ID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if cost := (len(hit.Text) + 2) / 3; cost <= left {
			left -= cost
			hit.Score = h.Score
			out = append(out, hit)
		}
	}
	return out, nil
}

// Read implements Index.
func (s *DB) Read(ctx context.Context, id core.Identity, chunkID string) (Hit, error) {
	p, err := s.check(id)
	if err != nil {
		return Hit{}, err
	}
	if len(p.Collections) == 0 {
		return Hit{}, ErrNotFound
	}
	where, args := readable(p)
	var h Hit
	var provenance string
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT t.id, t.document_id, d.title, t.text, d.provenance FROM kb_chunks t
		JOIN kb_documents d ON d.id = t.document_id WHERE t.id = ? AND `+where, append([]any{chunkID}, args...)...).
		Scan(&h.ChunkID, &h.DocumentID, &h.Title, &h.Text, &provenance)
	if errors.Is(err, sql.ErrNoRows) {
		return Hit{}, ErrNotFound
	}
	if err != nil {
		return Hit{}, fmt.Errorf("rag: read: %w", err)
	}
	h.Trust, _ = core.ParseTrust(provenance)
	return h, nil
}

// Delete implements Index.
func (s *DB) Delete(ctx context.Context, id core.Identity, documentID string) error {
	if err := s.operator(id); err != nil {
		return err
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	doc, err := s.document(ctx, "d.id = ?", documentID)
	if err != nil {
		return err
	}
	if err := s.allowedCollection(ctx, id, doc.Collection); err != nil {
		return err
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteDocument(ctx, tx, id, documentID); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteDocument(ctx context.Context, tx *sql.Tx, id core.Identity, documentID string) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM kb_documents WHERE id = ? AND EXISTS (
		SELECT 1 FROM kb_acl WHERE collection_id = kb_documents.collection_id AND profile_id = ?)`, documentID, id.Profile)
	if err != nil {
		return fmt.Errorf("rag: delete: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, ErrForbidden)
	}
	return nil
}

// Backfill embeds the chunks that have no vector of the current model and
// returns how many it embedded, at most limit (all of them when limit is
// negative). Like the memory backfill it is an operator
// action over every collection of the agent: it returns no content.
func (s *DB) Backfill(ctx context.Context, id core.Identity, limit int) (int, error) {
	if err := s.operator(id); err != nil {
		return 0, err
	}
	e := s.embedder()
	if e == nil {
		return 0, nil
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id, text FROM kb_chunks c WHERE NOT EXISTS (
		SELECT 1 FROM vectors v WHERE v.kind = 'chunk' AND v.ref_id = c.id AND v.model = ? AND v.dim = ?) ORDER BY seq LIMIT ?`, e.Model(), e.Dim(), limit)
	if err != nil {
		return 0, fmt.Errorf("rag: backfill: %w", err)
	}
	defer rows.Close()
	var docs []hybrid.Doc
	for rows.Next() {
		var d hybrid.Doc
		if err := rows.Scan(&d.Ref, &d.Text); err != nil {
			return 0, fmt.Errorf("rag: backfill: %w", err)
		}
		docs = append(docs, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(docs) == 0 {
		return 0, err
	}
	// Stored in small groups, so a failure keeps what was already paid for.
	done := 0
	for group := range slices.Chunk(docs, 32) {
		vectors, err := hybrid.Vectors(ctx, e, id, group)
		if err != nil {
			return done, fmt.Errorf("rag: backfill: %w", err)
		}
		for i, d := range group {
			if err := put(ctx, s.cfg.DB, e.Model(), d, vectors[i]); err != nil {
				return done, err
			}
		}
		done += len(group)
	}
	if _, err := s.cfg.DB.ExecContext(ctx, "UPDATE kb_collections SET embed_model = ?", e.Model()); err != nil {
		return 0, fmt.Errorf("rag: backfill: %w", err)
	}
	return len(docs), nil
}

// Reindex implements Index. Nothing changes if any embedding fails.
func (s *DB) Reindex(ctx context.Context, id core.Identity, model string) error {
	if err := s.operator(id); err != nil {
		return err
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	where, args := collectionACL(s.cfg.Profiles[id.Profile])
	var inaccessible bool
	if err := s.cfg.DB.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM kb_collections c WHERE NOT ("+where+"))", args...).Scan(&inaccessible); err != nil {
		return err
	}
	if inaccessible {
		return ErrForbidden
	}
	if s.cfg.NewEmbedder == nil {
		return fmt.Errorf("%w: no embedder factory", ErrInvalid)
	}
	e, err := s.cfg.NewEmbedder(model)
	if err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	if e == nil {
		return ErrInvalid
	}
	rows, err := s.cfg.DB.QueryContext(ctx, "SELECT id, text FROM kb_chunks ORDER BY seq")
	if err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	defer rows.Close()
	var docs []hybrid.Doc
	for rows.Next() {
		var d hybrid.Doc
		if err := rows.Scan(&d.Ref, &d.Text); err != nil {
			return fmt.Errorf("rag: reindex: %w", err)
		}
		docs = append(docs, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	vectors, err := hybrid.Vectors(ctx, e, id, docs)
	if err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM vectors WHERE kind = 'chunk'"); err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	for i, d := range docs {
		if err := put(ctx, tx, e.Model(), d, vectors[i]); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE kb_collections SET embed_model = ?", e.Model()); err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("rag: reindex: %w", err)
	}
	s.mu.Lock()
	s.cfg.Embedder = e
	s.mu.Unlock()
	return nil
}
