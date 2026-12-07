package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	client "github.com/machbase/neo-client/v2"
	"github.com/machbase/neo-client/v2/api"
)

type jsonWriteDecoder struct {
	reader       *json.Decoder
	db           string
	columns      []string
	columnTypes  []api.DataType
	tableName    string
	timeformat   string
	timeLocation *time.Location
	row          int
	done         bool
}

func newJSONWriteDecoder(in io.Reader) (*jsonWriteDecoder, error) {
	dec := &jsonWriteDecoder{reader: json.NewDecoder(in)}
	dec.reader.UseNumber()
	if err := dec.delimiter('{'); err != nil {
		return nil, err
	}
	seenDB := false
	for dec.reader.More() {
		key, err := dec.key()
		if err != nil {
			return nil, err
		}
		switch {
		case strings.EqualFold(key, "db"):
			if seenDB {
				return nil, errors.New("duplicate db field")
			}
			seenDB = true
			if err := dec.reader.Decode(&dec.db); err != nil {
				return nil, err
			}
		case strings.EqualFold(key, "data"):
			if err := dec.readDataHeader(); err != nil {
				return nil, err
			}
			return dec, nil
		case strings.EqualFold(key, "table"), strings.EqualFold(key, "reply"):
			var value string
			if err := dec.reader.Decode(&value); err != nil {
				return nil, err
			}
		default:
			if err := dec.skipValue(); err != nil {
				return nil, err
			}
		}
	}
	if err := dec.delimiter('}'); err != nil {
		return nil, err
	}
	return nil, errors.New("data field is required")
}

func (dec *jsonWriteDecoder) readDataHeader() error {
	if err := dec.delimiter('{'); err != nil {
		return err
	}
	seenColumns := false
	for dec.reader.More() {
		key, err := dec.key()
		if err != nil {
			return err
		}
		switch {
		case strings.EqualFold(key, "columns"):
			if seenColumns {
				return errors.New("duplicate data.columns field")
			}
			seenColumns = true
			if err := dec.reader.Decode(&dec.columns); err != nil {
				return err
			}
			if len(dec.columns) == 0 {
				return errors.New("data.columns must be a non-empty array")
			}
		case strings.EqualFold(key, "rows"):
			if !seenColumns {
				return errors.New("data.columns must precede data.rows")
			}
			return dec.delimiter('[')
		default:
			if err := dec.skipValue(); err != nil {
				return err
			}
		}
	}
	if err := dec.delimiter('}'); err != nil {
		return err
	}
	return errors.New("data.rows field is required")
}

func (dec *jsonWriteDecoder) key() (string, error) {
	token, err := dec.reader.Token()
	if err != nil {
		return "", err
	}
	key, ok := token.(string)
	if !ok {
		return "", errors.New("expected JSON object field")
	}
	return key, nil
}

func (dec *jsonWriteDecoder) delimiter(want json.Delim) error {
	token, err := dec.reader.Token()
	if err != nil {
		return err
	}
	if token != want {
		return fmt.Errorf("expected JSON delimiter %q", want)
	}
	return nil
}

func (dec *jsonWriteDecoder) skipValue() error {
	token, err := dec.reader.Token()
	if err != nil {
		return err
	}
	open, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	if open != '{' && open != '[' {
		return errors.New("invalid JSON value")
	}
	depth := 1
	for depth > 0 {
		token, err = dec.reader.Token()
		if err != nil {
			return err
		}
		if delim, ok := token.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

func (dec *jsonWriteDecoder) NextRow() ([]any, []string, error) {
	if dec.done {
		return nil, nil, io.EOF
	}
	if !dec.reader.More() {
		if err := dec.finish(); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, nil, err
		}
		dec.done = true
		return nil, nil, io.EOF
	}

	var fields []any
	if err := dec.reader.Decode(&fields); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, nil, err
	}
	dec.row++
	if len(fields) != len(dec.columnTypes) {
		return nil, nil, fmt.Errorf("rows[%d] number of columns not matched (%d); table '%s' has %d columns",
			dec.row, len(fields), dec.tableName, len(dec.columnTypes))
	}
	values := make([]any, len(fields))
	for i, field := range fields {
		if field == nil {
			continue
		}
		value, err := dec.columnTypes[i].Apply(field, dec.timeformat, dec.timeLocation)
		if err != nil {
			return nil, nil, fmt.Errorf("rows[%d] column[%d] is not a %s, but %T", dec.row, i, dec.columnTypes[i], field)
		}
		values[i] = value
	}
	return values, nil, nil
}

func jsonWriteColumnTypes(names []string, columns client.Columns, tableName string) ([]api.DataType, error) {
	types := columns.DataTypes()
	result := make([]api.DataType, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		upper := strings.ToUpper(name)
		if seen[upper] {
			return nil, fmt.Errorf("duplicate column %q", name)
		}
		seen[upper] = true
		found := false
		for i, column := range columns {
			if column.Name == upper {
				result = append(result, types[i])
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("column %q not found in the table %q", name, tableName)
		}
	}
	return result, nil
}

func (dec *jsonWriteDecoder) finish() error {
	if err := dec.delimiter(']'); err != nil {
		return err
	}
	if dec.reader.More() {
		return errors.New("data.rows must be the last field in data")
	}
	if err := dec.delimiter('}'); err != nil {
		return err
	}
	if dec.reader.More() {
		return errors.New("data must be the last top-level field")
	}
	if err := dec.delimiter('}'); err != nil {
		return err
	}
	if _, err := dec.reader.Token(); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("unexpected content after JSON object")
	}
	return nil
}
