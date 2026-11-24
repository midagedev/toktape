package eval

import "fmt"

// parsePyCSV reads CSV the way Python's csv module reads the excel dialect
// with no newline translation and strict=False, which is how fetch_data.py reads the
// KMMLU files: a row ends at \n, \r or \r\n outside quotes, a quote inside a
// quoted field is doubled, a stray quote in an unquoted field is kept, and a
// character after a closing quote joins the field. An empty line is an empty
// row (csv.DictReader then skips it). encoding/csv is not used: it removes the
// \r of a \r\n inside a quoted field and refuses bare quotes, so the same file
// would give other strings, and the item text is what is hashed.
func parsePyCSV(data []byte) [][]string {
	const (
		startRecord = iota
		startField
		inField
		inQuoted
		quoteInQuoted
		eatCRNL
	)
	var (
		rows  [][]string
		row   []string
		field []byte
		state = startRecord
	)
	endField := func() {
		row = append(row, string(field))
		field = field[:0]
	}
	endRow := func() {
		rows = append(rows, row)
		row = nil
	}
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch state {
		case startRecord:
			if c == '\n' || c == '\r' {
				endRow()
				if c == '\r' {
					state = eatCRNL
				}
				continue
			}
			state = startField
			i-- // the character starts the first field
		case startField:
			switch c {
			case '\n', '\r':
				endField()
				endRow()
				state = startRecord
				if c == '\r' {
					state = eatCRNL
				}
			case '"':
				state = inQuoted
			case ',':
				endField()
			default:
				field = append(field, c)
				state = inField
			}
		case inField:
			switch c {
			case '\n', '\r':
				endField()
				endRow()
				state = startRecord
				if c == '\r' {
					state = eatCRNL
				}
			case ',':
				endField()
				state = startField
			default:
				field = append(field, c)
			}
		case inQuoted:
			if c == '"' {
				state = quoteInQuoted
			} else {
				field = append(field, c)
			}
		case quoteInQuoted:
			switch c {
			case '"':
				field = append(field, '"')
				state = inQuoted
			case ',':
				endField()
				state = startField
			case '\n', '\r':
				endField()
				endRow()
				state = startRecord
				if c == '\r' {
					state = eatCRNL
				}
			default:
				field = append(field, c)
				state = inField
			}
		case eatCRNL:
			state = startRecord
			if c != '\n' {
				i-- // a lone \r ended the row; this character starts the next
			}
		}
	}
	switch state {
	case inField, inQuoted, quoteInQuoted:
		endField()
		endRow()
	case startField:
		endField()
		endRow()
	}
	return rows
}

// dictRows is csv.DictReader over parsed rows: the first row names the
// columns, an empty row is skipped, and a row without a column the caller
// needs is an error by name, never a missing value read as "".
func dictRows(rows [][]string, want ...string) ([]map[string]string, error) {
	if len(rows) == 0 {
		return nil, fmt.Errorf("the file has no header row")
	}
	header := rows[0]
	index := map[string]int{}
	for i, h := range header {
		if _, dup := index[h]; !dup {
			index[h] = i
		}
	}
	for _, w := range want {
		if _, ok := index[w]; !ok {
			return nil, fmt.Errorf("no %q column (columns: %v)", w, header)
		}
	}
	var out []map[string]string
	for _, r := range rows[1:] {
		if len(r) == 0 {
			continue
		}
		m := make(map[string]string, len(want))
		for _, w := range want {
			i := index[w]
			if i >= len(r) {
				return nil, fmt.Errorf("a row has %d fields, no value for %q", len(r), w)
			}
			m[w] = r[i]
		}
		out = append(out, m)
	}
	return out, nil
}
