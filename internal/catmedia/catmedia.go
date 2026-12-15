// Package catmedia is the media library of an agent: photos, short videos,
// PDFs and external links (for example a Canva share link) attached to the
// products of its catalog. Everything lives under <agent dir>/media: the files
// and an index.yaml that names each item and the product it belongs to. The
// agent can only send what the index lists, and only from that directory.
package catmedia

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/media/storage"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Dir is the media directory inside the agent directory; IndexFile lists its items.
const (
	Dir       = "media"
	IndexFile = "index.yaml"
)

// Kind is the type of an item.
type Kind string

// The kinds of items.
const (
	Image Kind = "image"
	Video Kind = "video"
	PDF   Kind = "pdf"
	Link  Kind = "link"
)

// Size limits. WhatsApp accepts up to 16 MB for an image or a video; a photo of
// a catalog item never needs more than 5 MB, and a video under 15 MB (the limit
// of the owner media sender) is sent as it is.
const (
	MaxImage    = 5 << 20
	MaxVideo    = 15_000_000
	MaxPDF      = 15_000_000
	MaxURL      = 500
	maxItems    = 500
	maxIndexLen = 1 << 20
)

// Refusals.
var (
	ErrNotFound = errors.New("catmedia: no such media item")
	ErrType     = errors.New("catmedia: only JPEG, PNG, WebP, MP4 video and PDF files can be added, and the content must match")
	ErrTooLarge = errors.New("catmedia: the file is empty or over the size limit of its type")
	ErrURL      = errors.New("catmedia: a link must be an https address without credentials, at most 500 characters")
	ErrIndex    = errors.New("catmedia: invalid media index")
)

// Item is one entry of the index.
type Item struct {
	// ID is a lowercase slug the agent uses to send the item.
	ID string `yaml:"id" json:"id"`
	// Product names the catalog item, for example "demo-101 blue backpack".
	Product string `yaml:"product" json:"product"`
	// Keywords help to find the item (a color, a reference).
	Keywords []string `yaml:"keywords,omitempty" json:"keywords,omitempty"`
	// Tags describe what the item shows (for example "blue", "backpack"). The
	// owner may declare them; the opt-in autotagger fills them for untagged images.
	Tags []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	// TagsHash is the SHA-256 of the file the autotagger described. It is empty for
	// owner-declared tags, which the autotagger never overwrites.
	TagsHash string `yaml:"tags_hash,omitempty" json:"-"`
	Kind     Kind   `yaml:"kind" json:"kind"`
	// File is a file name inside the media directory (image, video, pdf).
	File string `yaml:"file,omitempty" json:"file,omitempty"`
	// URL is the address of a link item.
	URL     string `yaml:"url,omitempty" json:"url,omitempty"`
	Caption string `yaml:"caption,omitempty" json:"caption,omitempty"`
}

type indexFile struct {
	Items []Item `yaml:"items"`
}

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)

// Library is the media of one agent.
type Library struct {
	home   storage.Home
	tenant core.TenantID
	dir    string
	items  []Item
}

// Open reads the tenant index. A missing media directory or index is empty.
func Open(home storage.Home, tenant core.TenantID) (*Library, error) {
	if home == nil || !core.ValidTenantID(tenant) {
		return nil, core.ErrInvalidTenantID
	}
	root, err := home.TenantSubRoot(tenant, ".")
	if err != nil {
		return nil, err
	}
	defer root.Close()
	l := &Library{home: home, tenant: tenant, dir: filepath.Join(root.Name(), Dir)}
	media, err := storage.OpenDir(root, Dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrIndex, err)
	}
	defer media.Close()
	return l, l.load(media)
}

func (l *Library) load(root *os.Root) error {
	file, err := storage.OpenRegular(root, IndexFile, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrIndex, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxIndexLen+1))
	if err != nil || len(data) > maxIndexLen {
		return fmt.Errorf("%w: unreadable or oversized index", ErrIndex)
	}
	var f indexFile
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: %v", ErrIndex, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: expected one YAML document", ErrIndex)
	}
	if len(f.Items) > maxItems {
		return fmt.Errorf("%w: more than %d items", ErrIndex, maxItems)
	}
	seen := map[string]bool{}
	for _, it := range f.Items {
		if err := it.validate(); err != nil {
			return fmt.Errorf("%w: %s: %v", ErrIndex, it.ID, err)
		}
		if seen[it.ID] {
			return fmt.Errorf("%w: duplicate id %s", ErrIndex, it.ID)
		}
		seen[it.ID] = true
	}
	l.items = f.Items
	return nil
}

func (it Item) validate() error {
	if !slugRe.MatchString(it.ID) {
		return errors.New("the id must be a lowercase slug")
	}
	if strings.TrimSpace(it.Product) == "" || len(it.Product) > 200 || len(it.Caption) > 300 || len(it.Keywords) > 20 {
		return errors.New("product, caption or keywords out of bounds")
	}
	if len(it.Tags) > maxTags*2 || len(it.TagsHash) > 64 {
		return errors.New("tags out of bounds")
	}
	for _, tag := range it.Tags {
		if len(tag) > 80 || strings.ContainsFunc(tag, unicode.IsControl) {
			return errors.New("tags out of bounds")
		}
	}
	switch it.Kind {
	case Image, Video, PDF:
		if it.URL != "" || it.File == "" || it.File == "." || it.File == IndexFile || it.File != filepath.Base(it.File) || !filepath.IsLocal(it.File) || strings.ContainsAny(it.File, "\\\x00") {
			return errors.New("a file item needs a plain file name and no url")
		}
	case Link:
		if it.File != "" {
			return errors.New("a link item has no file")
		}
		return CheckURL(it.URL)
	default:
		return fmt.Errorf("unknown kind %q", it.Kind)
	}
	return nil
}

// CheckURL accepts an https address with a host and no credentials.
func CheckURL(raw string) error {
	if raw == "" || len(raw) > MaxURL || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return ErrURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || !strings.Contains(u.Hostname(), ".") {
		return ErrURL
	}
	return nil
}

// Dir returns the absolute media directory.
func (l *Library) Dir() string { return l.dir }

// Items returns the items, sorted by product and id.
func (l *Library) Items() []Item {
	out := slices.Clone(l.items)
	for i := range out {
		out[i].Keywords = slices.Clone(out[i].Keywords)
		out[i].Tags = slices.Clone(out[i].Tags)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Product != out[j].Product {
			return out[i].Product < out[j].Product
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns the item with the id.
func (l *Library) Get(id string) (Item, bool) {
	for _, it := range l.items {
		if it.ID == strings.TrimSpace(id) {
			it.Keywords = slices.Clone(it.Keywords)
			it.Tags = slices.Clone(it.Tags)
			return it, true
		}
	}
	return Item{}, false
}

var fold = strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n",
	"Á", "a", "É", "e", "Í", "i", "Ó", "o", "Ú", "u", "Ü", "u", "Ñ", "n")

func normalize(s string) string {
	return strings.ToLower(fold.Replace(s))
}

// tokens splits into lowercase words without accents; a plural "s" is dropped
// so that "blancos" finds "blanco".
func tokens(s string) []string {
	words := strings.FieldsFunc(normalize(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for i, w := range words {
		if len(w) > 3 && strings.HasSuffix(w, "s") {
			words[i] = w[:len(w)-1]
		}
	}
	return words
}

// stop words never decide a match.
var stop = map[string]bool{"de": true, "la": true, "el": true, "los": true, "las": true, "un": true, "una": true, "para": true, "del": true,
	"foto": true, "imagen": true, "imagene": true, "video": true, "con": true, "en": true, "y": true, "me": true, "su": true}

// Find returns the items that best match a product name, reference, tag or words
// from the customer: those that share the most words with the query (stop words
// and one-letter words ignored). An empty result means the product has no media.
func (l *Library) Find(query string) []Item {
	var words []string
	for _, w := range tokens(query) {
		if len(w) > 1 && !stop[w] {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return nil
	}
	best := 0
	scores := make([]int, len(l.items))
	for i, it := range l.items {
		hay := map[string]bool{}
		for _, w := range tokens(it.Product + " " + it.ID + " " + strings.Join(it.Keywords, " ") + " " + strings.Join(it.Tags, " ") + " " + it.Caption) {
			hay[w] = true
		}
		for _, w := range words {
			if hay[w] {
				scores[i]++
			}
		}
		best = max(best, scores[i])
	}
	if best == 0 {
		return nil
	}
	var out []Item
	for i, it := range l.items {
		if scores[i] == best {
			it.Keywords = slices.Clone(it.Keywords)
			it.Tags = slices.Clone(it.Tags)
			out = append(out, it)
		}
	}
	return out
}

// Resolve checks the file of an item and describes it as an attachment: it must
// be a regular file inside the media directory (links that leave it are
// refused), within the size limit of its kind, and its content must match.
func (l *Library) Resolve(it Item) (core.Attachment, error) {
	item, ok := l.Get(it.ID)
	if !ok || item.Kind == Link {
		return core.Attachment{}, ErrNotFound
	}
	tenant, err := l.home.TenantSubRoot(l.tenant, ".")
	if err != nil {
		return core.Attachment{}, err
	}
	defer tenant.Close()
	root, err := storage.OpenDir(tenant, Dir, false)
	if err != nil {
		return core.Attachment{}, ErrNotFound
	}
	defer root.Close()
	f, err := storage.OpenRegular(root, item.File, os.O_RDONLY)
	if err != nil {
		return core.Attachment{}, ErrNotFound
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return core.Attachment{}, err
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return core.Attachment{}, err
	}
	mime, kind, err := sniff(head[:n])
	if err != nil || kind != item.Kind {
		return core.Attachment{}, ErrType
	}
	if info.Size() == 0 || info.Size() > limit(kind) {
		return core.Attachment{}, ErrTooLarge
	}
	return core.Attachment{
		Name: attachmentName(item, mime), MIME: mime, Size: info.Size(),
		Path: filepath.Join(root.Name(), item.File), Caption: item.Caption,
	}, nil
}

func attachmentName(it Item, mime string) string {
	return it.ID + map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "video/mp4": ".mp4", "application/pdf": ".pdf"}[mime]
}

func limit(k Kind) int64 {
	switch k {
	case Image:
		return MaxImage
	case Video:
		return MaxVideo
	}
	return MaxPDF
}

// sniff returns the MIME type and kind of a file by its content.
func sniff(head []byte) (string, Kind, error) {
	mime := http.DetectContentType(head)
	switch mime {
	case "image/png", "image/jpeg", "image/webp":
		return mime, Image, nil
	case "application/pdf":
		return mime, PDF, nil
	case "video/mp4":
		return mime, Video, nil
	}
	// DetectContentType knows only some MP4 brands; accept any ftyp box.
	if len(head) >= 12 && bytes.Equal(head[4:8], []byte("ftyp")) {
		return "video/mp4", Video, nil
	}
	return "", "", ErrType
}

// Slug turns a name into an id: lowercase letters, digits and dashes.
func Slug(s string) string {
	var b strings.Builder
	dash := true
	for _, r := range normalize(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// Add registers a product's HTTPS link or copies a tenant-relative media file.
// The catalog index is rewritten atomically.
func Add(home storage.Home, id core.Identity, quota storage.Quota, product, source, caption string, keywords []string) (Item, error) {
	product = strings.TrimSpace(product)
	slug := Slug(product)
	if slug == "" || len(product) > 200 || len(caption) > 300 {
		return Item{}, errors.New("catmedia: invalid product name or caption")
	}
	tenant, err := openOwnerRoot(home, id)
	if err != nil {
		return Item{}, err
	}
	defer tenant.Close()
	lock, err := storage.LockWrites(context.Background(), tenant)
	if err != nil {
		return Item{}, err
	}
	defer lock.Close()
	root, err := storage.OpenDir(tenant, Dir, true)
	if err != nil {
		return Item{}, err
	}
	defer root.Close()
	var library Library
	if err := library.load(root); err != nil {
		return Item{}, err
	}
	if len(library.items) >= maxItems {
		return Item{}, fmt.Errorf("catmedia: at most %d items", maxItems)
	}
	item := Item{Product: product, Caption: strings.TrimSpace(caption), Keywords: slices.Clone(keywords)}
	var data []byte
	if strings.HasPrefix(strings.ToLower(source), "http://") || strings.HasPrefix(strings.ToLower(source), "https://") {
		item.ID, item.Kind, item.URL = library.freeID(slug+"-link"), Link, source
	} else {
		b, kind, mime, err := readSource(tenant, source)
		if err != nil {
			return Item{}, err
		}
		data = b
		item.Kind = kind
		item.ID = library.freeID(slug + "-" + string(kind))
		item.File = attachmentName(item, mime)
	}
	if err := item.validate(); err != nil {
		return Item{}, err
	}
	library.items = append(library.items, item)
	index, indexGrowth, err := encodeIndex(root, library.items)
	if err != nil {
		return Item{}, err
	}
	if err := storage.CheckQuota(tenant, quota, id, int64(len(data))+indexGrowth); err != nil {
		return Item{}, err
	}
	if item.File != "" {
		if err := writeNew(root, item.File, data); err != nil {
			return Item{}, err
		}
	}
	if err := storage.WriteAtomic(root, IndexFile, index); err != nil {
		if item.File != "" {
			err = errors.Join(err, root.Remove(item.File))
		}
		return Item{}, err
	}
	return item, nil
}

// Remove deletes a catalog item from the index and removes the file when no
// remaining item refers to it.
func Remove(home storage.Home, id core.Identity, itemID string) error {
	tenant, err := openOwnerRoot(home, id)
	if err != nil {
		return err
	}
	defer tenant.Close()
	lock, err := storage.LockWrites(context.Background(), tenant)
	if err != nil {
		return err
	}
	defer lock.Close()
	root, err := storage.OpenDir(tenant, Dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	defer root.Close()
	var library Library
	if err := library.load(root); err != nil {
		return err
	}
	i := slices.IndexFunc(library.items, func(item Item) bool { return item.ID == itemID })
	if i < 0 {
		return ErrNotFound
	}
	item := library.items[i]
	library.items = slices.Delete(library.items, i, i+1)
	index, _, err := encodeIndex(root, library.items)
	if err != nil {
		return err
	}
	if err := storage.WriteAtomic(root, IndexFile, index); err != nil {
		return err
	}
	if item.File != "" && !slices.ContainsFunc(library.items, func(other Item) bool { return other.File == item.File }) {
		// The index no longer lists the item, so a retry would get ErrNotFound and the
		// file would stay forever: report success and make the leftover visible.
		if err := root.Remove(item.File); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("catmedia: the item was removed from the index but its file could not be deleted",
				"tenant", id.Tenant, "item", itemID, "file", item.File, "err", err)
		}
	}
	if item.Kind == Video {
		if err := root.Remove(PosterName(item.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("catmedia: the video was removed but its poster frame could not be deleted",
				"tenant", id.Tenant, "item", itemID, "err", err)
		}
	}
	return nil
}

func openOwnerRoot(home storage.Home, id core.Identity) (*os.Root, error) {
	if home == nil || !id.Valid() || id.EffectiveTrust() < core.TrustOwner {
		return nil, core.ErrPermissionDenied
	}
	return home.TenantSubRoot(id.Tenant, ".")
}

func (l *Library) freeID(base string) string {
	id := base
	for suffix := 2; ; suffix++ {
		if _, taken := l.Get(id); !taken {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, suffix)
	}
}

func readSource(tenant *os.Root, path string) ([]byte, Kind, string, error) {
	if !filepath.IsLocal(path) || path == "." || filepath.Clean(path) != path {
		return nil, "", "", ErrType
	}
	root, name := tenant, filepath.Base(path)
	if dir := filepath.Dir(path); dir != "." {
		var err error
		root, err = storage.OpenDir(tenant, dir, false)
		if err != nil {
			return nil, "", "", err
		}
		defer root.Close()
	}
	file, err := storage.OpenRegular(root, name, os.O_RDONLY)
	if err != nil {
		return nil, "", "", err
	}
	defer file.Close()
	b, err := io.ReadAll(io.LimitReader(file, MaxVideo+1))
	if err != nil {
		return nil, "", "", err
	}
	if len(b) == 0 || len(b) > MaxVideo {
		return nil, "", "", ErrTooLarge
	}
	mime, kind, err := sniff(b[:min(len(b), 512)])
	if err != nil {
		return nil, "", "", err
	}
	if int64(len(b)) > limit(kind) {
		return nil, "", "", ErrTooLarge
	}
	return b, kind, mime, nil
}

func writeNew(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errors.Join(err, root.Remove(name))
	}
	return nil
}

func encodeIndex(root *os.Root, items []Item) ([]byte, int64, error) {
	b, err := yaml.Marshal(indexFile{Items: items})
	if err != nil {
		return nil, 0, err
	}
	if len(b) > maxIndexLen {
		return nil, 0, ErrTooLarge
	}
	info, err := root.Lstat(IndexFile)
	if errors.Is(err, os.ErrNotExist) {
		return b, int64(len(b)), nil
	}
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, ErrIndex
	}
	return b, max(0, int64(len(b))-info.Size()), nil
}
