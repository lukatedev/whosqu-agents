package orders

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// PDFDir is the tenant-relative directory of the order PDFs sent to customers.
const PDFDir = "files/orders"

// pdfName is a sent PDF: the order prefix and the random suffix
// outbound.WriteUniqueTenantFile adds.
var pdfName = regexp.MustCompile(`^(.+)-[0-9a-f]{16}\.pdf$`)

// PDFPrefix is the file name prefix of an order's PDFs: the order id with any
// character other than a letter, digit, '-' or '_' replaced by '_'.
func PDFPrefix(orderID string) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, orderID)
	if safe == "" {
		safe = "order"
	}
	return safe
}

// EraseSubjectPDFs removes the PDFs sent for the subject's orders from the
// tenant root. Call it before EraseSubject, which deletes the rows naming them.
func EraseSubjectPDFs(ctx context.Context, db *sql.DB, tenant *os.Root, principal core.PrincipalID) error {
	rows, err := db.QueryContext(ctx, "SELECT id FROM orders WHERE contact_id = ? OR conversation_id IN (SELECT id FROM conversations WHERE principal_id = ? AND group_id = '')",
		string(principal), string(principal))
	if err != nil {
		return err
	}
	prefixes := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		prefixes[PDFPrefix(id)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(prefixes) == 0 {
		return err
	}
	entries, err := fs.ReadDir(tenant.FS(), PDFDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, en := range entries {
		m := pdfName.FindStringSubmatch(en.Name())
		if m == nil || !prefixes[m[1]] || !en.Type().IsRegular() {
			continue
		}
		if err := tenant.Remove(path.Join(PDFDir, en.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
