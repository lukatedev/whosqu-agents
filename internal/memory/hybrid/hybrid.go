// Package hybrid is the retrieval core shared by memory and rag: FTS5 plus
// vector search fused with reciprocal rank fusion. The caller's visibility
// filter is part of every statement, so rows outside it are never ranked.
package hybrid

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	_ "modernc.org/sqlite/vec"
)

const (
	candidates    = 40
	rrfK          = 60
	keywordMargin = 0.05
	maxTerms      = 32
	batch         = 32
)

type Embedder = ext.Embedder

// Threshold is the minimum cosine similarity for a hit of a model. Scales differ
// widely between models. EmbeddingGemma 2 was calibrated on a private set of
// Spanish cases (ADR 0003), nomic comes from a smoke test and the Gemini value
// is PROPOSED and not calibrated.
func Threshold(model string) float64 {
	switch {
	case strings.Contains(model, "embeddinggemma"):
		return 0.70
	case strings.Contains(model, "nomic"):
		return 0.27
	case strings.Contains(model, "gemini-embedding"):
		return 0.60
	}
	return 0.50
}

// Source describes one searchable table. From must alias the table as t, and
// Where must restrict it to what the caller may see.
type Source struct {
	Kind  string // vectors.kind
	FTS   string // FTS5 table
	From  string // "<table> t [JOIN ...]"
	Where string
	Args  []any
}

// Query is one search. A nil Vector means no embeddings are available: only
// rows containing every term of the text are returned.
type Query struct {
	Text      string
	Model     string
	Vector    []float32
	Threshold float64 // zero means Threshold(Model)
	Limit     int
}

// Hit is a row that passed the threshold.
type Hit struct {
	ID    string
	Score float64
}

var stopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields("a al algo como con cual cuando de del dime donde el ella en es esa ese eso esta este esto fue ha hay la las le les lo los me mi mis muy no nos o para pero por que qué se si sin sobre son su sus te tiene tu un una uno y ya yo cómo cuál cuándo dónde sí tú él " +
		"a an and are as at be but by do does for from how i in is it its me my of on or so that the this to was what when where which who why with you your") {
		m[w] = true
	}
	return m
}()

// Terms splits text into quoted FTS5 terms without common words.
func Terms(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.Mn, r)
	})
	var out, all []string
	seen := map[string]bool{}
	for _, w := range words {
		if seen[w] {
			continue
		}
		seen[w] = true
		all = append(all, `"`+w+`"`)
		if !stopwords[w] {
			out = append(out, `"`+w+`"`)
		}
	}
	if len(out) == 0 {
		out = all
	}
	return out[:min(len(out), maxTerms)]
}

// Encode stores a vector as little-endian float32.
func Encode(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// KeywordHit reports whether a row of src contains every term of text, so the
// search can do without embedding it. With fewer than three significant terms an
// unrelated row could hide the one that answers with other words, and a text cut
// at maxTerms was not compared in full.
func KeywordHit(ctx context.Context, db *sql.DB, src Source, text string) (bool, error) {
	terms := Terms(text)
	if len(terms) < 3 || len(terms) == maxTerms || stopwords[strings.Trim(terms[0], `"`)] {
		return false, nil
	}
	found := false
	stmt := "SELECT 1 FROM " + src.From + " JOIN " + src.FTS + " ON " + src.FTS + ".rowid = t.seq WHERE " +
		src.FTS + " MATCH ? AND (" + src.Where + ") LIMIT 1"
	err := each(ctx, db, stmt, append([]any{strings.Join(terms, " AND ")}, src.Args...), func(*sql.Rows) error {
		found = true
		return nil
	})
	return found, err
}

// Search returns the best rows of src, best first.
func Search(ctx context.Context, db *sql.DB, src Source, q Query) ([]Hit, error) {
	if q.Limit <= 0 {
		return nil, nil
	}
	if q.Threshold == 0 {
		q.Threshold = Threshold(q.Model)
	}
	scores := map[string]float64{}
	similar := map[string]float64{}
	full := map[string]bool{}
	terms := Terms(q.Text)
	if len(terms) > 0 {
		match := func(op string) ([]string, error) {
			stmt := "SELECT t.id FROM " + src.From + " JOIN " + src.FTS + " ON " + src.FTS + ".rowid = t.seq WHERE " +
				src.FTS + " MATCH ? AND (" + src.Where + ") ORDER BY bm25(" + src.FTS + "), t.seq LIMIT ?"
			args := append([]any{strings.Join(terms, op)}, src.Args...)
			var ids []string
			err := each(ctx, db, stmt, append(args, candidates), func(r *sql.Rows) error {
				var id string
				err := r.Scan(&id)
				ids = append(ids, id)
				return err
			})
			return ids, err
		}
		any_, err := match(" OR ")
		if err != nil {
			return nil, err
		}
		all, err := match(" AND ")
		if err != nil {
			return nil, err
		}
		for _, id := range all {
			full[id] = true
		}
		for rank, id := range any_ {
			scores[id] += 1 / float64(rrfK+rank+1)
			// The best lexical match counts twice: an exact keyword hit must not
			// sink under many notes that are only broadly similar.
			if rank == 0 {
				scores[id] += 1 / float64(rrfK+1)
			}
		}
	}
	if len(q.Vector) > 0 {
		stmt := "SELECT t.id, 1 - vec_distance_cosine(v.embedding, ?) AS sim FROM " + src.From +
			" JOIN vectors v ON v.kind = ? AND v.ref_id = t.id AND v.model = ? AND v.dim = ? WHERE (" + src.Where + ")"
		base := append([]any{Encode(q.Vector), src.Kind, q.Model, len(q.Vector)}, src.Args...)
		rank := 0
		err := each(ctx, db, stmt+" ORDER BY sim DESC, t.seq LIMIT ?", append(slices.Clone(base), candidates), func(r *sql.Rows) error {
			var id string
			var sim float64
			if err := r.Scan(&id, &sim); err != nil {
				return err
			}
			rank++
			similar[id] = sim
			scores[id] += 1 / float64(rrfK+rank)
			return nil
		})
		if err != nil {
			return nil, err
		}
		// Keyword hits outside the nearest vectors still need their similarity.
		var missing []any
		for id := range scores {
			if _, ok := similar[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			in := strings.TrimSuffix(strings.Repeat("?,", len(missing)), ",")
			err := each(ctx, db, stmt+" AND t.id IN ("+in+")", append(base, missing...), func(r *sql.Rows) error {
				var id string
				var sim float64
				err := r.Scan(&id, &sim)
				similar[id] = sim
				return err
			})
			if err != nil {
				return nil, err
			}
		}
	}
	var out []Hit
	for id, score := range scores {
		sim, ok := similar[id]
		if (ok && sim >= q.Threshold) || (full[id] && (!ok || sim >= q.Threshold-keywordMargin)) {
			out = append(out, Hit{ID: id, Score: score})
		}
	}
	slices.SortFunc(out, func(a, b Hit) int { return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.ID, b.ID)) })
	return out[:min(len(out), q.Limit)], nil
}

func each(ctx context.Context, db *sql.DB, stmt string, args []any, scan func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return fmt.Errorf("hybrid: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return fmt.Errorf("hybrid: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("hybrid: %w", err)
	}
	return nil
}

// queryTimeout bounds the embedding of a query so that a cold or stuck brain
// cannot hold a user turn; the search then falls back to keywords.
var queryTimeout = 8 * time.Second

// warnEvery is the minimum time between two fallback warnings.
const warnEvery = time.Minute

var lastWarn atomic.Int64 // unix nanoseconds of the last warning

// warnFallback logs that searches run without vectors, at most once a minute, so
// that an unreachable brain, a wrong dimension or a model mismatch is visible
// without flooding the log. The error carries no query text.
func warnFallback(model string, err error) {
	now := time.Now().UnixNano()
	last := lastWarn.Load()
	if now-last < int64(warnEvery) || !lastWarn.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("memory search: query embedding failed, using keyword-only search", "model", model, "error", err)
}

type sharedKey struct{}

type sharedQuery struct {
	done        bool
	model, text string
	vector      []float32
}

// ShareQueryVector makes sequential searches under the returned context embed
// the same text once, a failure included. Use it for one identity only.
func ShareQueryVector(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedKey{}, &sharedQuery{})
}

// QueryVector embeds one query. It returns nil, without failing the search, when
// there is no embedder or it fails or times out; failures are logged (rate
// limited).
func QueryVector(ctx context.Context, e Embedder, id core.Identity, text string) []float32 {
	if e == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	shared, _ := ctx.Value(sharedKey{}).(*sharedQuery)
	if shared == nil {
		return queryVector(ctx, e, id, text)
	}
	if !shared.done || shared.model != e.Model() || shared.text != text {
		*shared = sharedQuery{done: true, model: e.Model(), text: text, vector: queryVector(ctx, e, id, text)}
	}
	return shared.vector
}

func queryVector(ctx context.Context, e Embedder, id core.Identity, text string) []float32 {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	v, err := e.Embed(ctx, id, true, []string{text})
	if err == nil && (len(v) != 1 || !validVector(v[0], e.Dim())) {
		err = errors.New("invalid query vector for the configured dimension")
	}
	if err != nil {
		warnFallback(e.Model(), err)
		return nil
	}
	return v[0]
}

// Doc is a text to index.
type Doc struct{ Ref, Text string }

// Vectors embeds documents in batches.
func Vectors(ctx context.Context, e Embedder, id core.Identity, docs []Doc) ([][]float32, error) {
	out := make([][]float32, 0, len(docs))
	for start := 0; start < len(docs); start += batch {
		part := docs[start:min(start+batch, len(docs))]
		texts := make([]string, len(part))
		for i, d := range part {
			texts[i] = d.Text
		}
		v, err := e.Embed(ctx, id, false, texts)
		if err != nil {
			return nil, fmt.Errorf("hybrid: embed: %w", err)
		}
		if len(v) != len(texts) || slices.ContainsFunc(v, func(x []float32) bool { return !validVector(x, e.Dim()) }) {
			return nil, fmt.Errorf("hybrid: embed: %d vectors for %d texts", len(v), len(texts))
		}
		out = append(out, v...)
	}
	return out, nil
}

func validVector(v []float32, dim int) bool {
	if dim <= 0 || len(v) != dim {
		return false
	}
	var norm float64
	for _, element := range v {
		f := float64(element)
		norm += f * f
	}
	return norm > 0 && !math.IsInf(norm, 0)
}

// Execer is satisfied by *sql.DB and *sql.Tx.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Put stores one vector. exists is a condition that must still hold, so that a
// vector computed for an old text is not attached to a changed or deleted row.
func Put(ctx context.Context, x Execer, kind, ref, model string, v []float32, exists string, args ...any) error {
	all := append([]any{kind, ref, model, len(v), Encode(v), time.Now().UnixMilli()}, args...)
	_, err := x.ExecContext(ctx, "INSERT OR REPLACE INTO vectors (kind, ref_id, model, dim, embedding, created_at) "+
		"SELECT ?, ?, ?, ?, ?, ? WHERE EXISTS ("+exists+")", all...)
	if err != nil {
		return fmt.Errorf("hybrid: store vector: %w", err)
	}
	return nil
}
