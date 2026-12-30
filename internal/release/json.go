package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// maxDepth is far more than an intent has.
	maxDepth = 16
	// maxInteger is the largest whole number that every reader of JSON reads
	// alike: a double's, and the largest that the canonical form allows.
	maxInteger = 1<<53 - 1
)

// parseObject reads text that must mean one thing to every reader: one JSON
// object, in valid UTF-8, in which no object names a field twice and every
// number is a whole one that no reader rounds.
//
// Not encoding/json's own decoding into a struct. That keeps the last of two
// fields and says nothing, and takes "SHA" for "sha", so this machine could
// read another intent than the page that showed it to the owner.
func parseObject(text string) (object, error) {
	if !utf8.ValidString(text) {
		return nil, errors.New("it is not valid UTF-8")
	}
	// Asked first, because the token reader below is not strict about commas.
	if !json.Valid([]byte(text)) {
		return nil, errors.New("it is not JSON")
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	v, err := parseValue(dec, 0)
	if err != nil {
		return nil, err
	}
	o, ok := v.(object)
	if !ok {
		return nil, errors.New("it is not an object")
	}
	return o, nil
}

// object is a JSON object. Its values are object, []any, string, int64, bool
// and nil.
type object map[string]any

func parseValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("it is nested too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("it is not JSON")
	}
	switch t := tok.(type) {
	case json.Number:
		return wholeNumber(t.String())
	case json.Delim:
		if t == '[' {
			list := []any{}
			for dec.More() {
				v, err := parseValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			_, err := dec.Token()
			return list, err
		}
		o := object{}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return nil, errors.New("it is not JSON")
			}
			name, _ := tok.(string)
			if _, twice := o[name]; twice {
				return nil, fmt.Errorf("it names the field %q twice", name)
			}
			if o[name], err = parseValue(dec, depth+1); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return o, err
	}
	return tok, nil
}

// wholeNumber takes a number in the one form the canonical text has: digits,
// so no sign, point or exponent.
func wholeNumber(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > maxInteger || strconv.FormatInt(n, 10) != s {
		return 0, fmt.Errorf("%s in it is not a whole number that every reader reads alike", s)
	}
	return n, nil
}

// text, whole and has read one field, by its exact name.
func (o object) text(name string) (string, error) {
	if s, ok := o[name].(string); ok && s != "" {
		return s, nil
	}
	return "", fmt.Errorf("it has no %s, or not as text", name)
}

func (o object) whole(name string) (int64, error) {
	if n, ok := o[name].(int64); ok {
		return n, nil
	}
	return 0, fmt.Errorf("it has no %s, or not as a whole number", name)
}

func (o object) has(name string) bool { _, ok := o[name]; return ok }
