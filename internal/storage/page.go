package storage

import (
	"fmt"
	"strings"

	"go.miloapis.com/activity/internal/metrics"
)

// DefaultMaxPageBytes is how much encoded JSON one page of results may hold.
// Decoding a page and encoding the response takes several times this much.
const DefaultMaxPageBytes int64 = 4 << 20

// pageQuery is a query for one page of JSON records, newest first.
type pageQuery struct {
	from       string
	json       string
	conditions []string

	// keys are the columns that order the page, all descending. The first is
	// the record's time. Queries read them back as page_key1, page_key2, ...
	keys []string

	// hourBucketed sorts by the hour of the first key before the key itself,
	// which matches the tables' sort keys and lets ClickHouse read in order.
	hourBucketed bool

	// returns are extra expressions to return for each row, over the page_key
	// names.
	returns []string

	limit    int32
	offset   int32
	maxBytes int64
}

// sql returns a statement whose rows are the record, whether it was sent, and
// then q.returns. It reads limit+1 rows but sends only those that fit in
// maxBytes, then one empty row with page_fits false if there are more. The
// driver receives a whole block before the first row can be read, so the limit
// has to be applied in the database. The first record is always sent, whatever
// its size, so that every page makes progress.
func (q pageQuery) sql() string {
	var columns, names, order, window []string
	if q.hourBucketed {
		order = append(order, fmt.Sprintf("toStartOfHour(%s) DESC", q.keys[0]))
	}
	for i, key := range q.keys {
		name := fmt.Sprintf("page_key%d", i+1)
		names = append(names, name)
		columns = append(columns, key+" AS "+name)
		order = append(order, key+" DESC")
		window = append(window, name+" DESC")
	}

	page := fmt.Sprintf("SELECT %s AS page_json, %s FROM %s", q.json, strings.Join(columns, ", "), q.from)
	if len(q.conditions) > 0 {
		page += " WHERE " + strings.Join(q.conditions, " AND ")
	}
	page += fmt.Sprintf(" ORDER BY %s LIMIT %d", strings.Join(order, ", "), q.limit+1)
	if q.offset > 0 {
		page += fmt.Sprintf(" OFFSET %d", q.offset)
	}

	maxBytes := pageBytesOrDefault(q.maxBytes)
	selected := append([]string{"if(page_fits, page_json, '')", "page_fits"}, q.returns...)
	return fmt.Sprintf("SELECT %s FROM ("+
		"SELECT *, CAST(page_row = 1 OR page_bytes <= %d, 'Bool') AS page_fits FROM ("+
		"SELECT page_json, %s, row_number() OVER page AS page_row, sum(length(page_json)) OVER page AS page_bytes FROM (%s) "+
		"WINDOW page AS (ORDER BY %s ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)) "+
		"WHERE page_row <= 2 OR page_bytes - length(page_json) <= %d) ORDER BY page_row",
		strings.Join(selected, ", "), maxBytes, strings.Join(names, ", "), page, strings.Join(window, ", "), maxBytes)
}

// pageLimiter decides which rows go on a page.
type pageLimiter struct {
	limit    int32
	maxBytes int64

	rows  int32
	bytes int64

	// more is set when a row was left for the next page, and short when that
	// was because of its size.
	more, short bool
}

func newPageLimiter(limit int32, maxBytes int64) *pageLimiter {
	return &pageLimiter{limit: limit, maxBytes: pageBytesOrDefault(maxBytes)}
}

// admit reports whether the next row goes on the page. It counts the size the
// record has once encoded again, which the database cannot see. After it
// returns false the page is complete.
func (p *pageLimiter) admit(record string, sent bool) bool {
	size := encodedSize(record)
	switch {
	case p.rows >= p.limit:
		p.more = true
	case !sent || p.rows > 0 && p.bytes+size > p.maxBytes:
		p.more, p.short = true, true
	default:
		p.rows++
		p.bytes += size
		return true
	}
	return false
}

// observe records a page that was cut short because of its size.
func (p *pageLimiter) observe(query string) {
	if p.short {
		metrics.QueryShortPages.WithLabelValues(query).Inc()
	}
}

// encodedSize is the size of a JSON record in a response, where the encoder
// writes each <, > and & as six bytes.
func encodedSize(record string) int64 {
	escaped := strings.Count(record, "<") + strings.Count(record, ">") + strings.Count(record, "&")
	return int64(len(record) + 5*escaped)
}

func pageBytesOrDefault(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return DefaultMaxPageBytes
	}
	return maxBytes
}
