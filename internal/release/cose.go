package release

import (
	"bytes"
	"errors"
	"fmt"
)

// The five entries of an ES256 key in COSE (RFC 9053 §2.1 and §7.1.1), which
// is what WebAuthn has a passkey answer with. Apple's and Google's passkeys
// use it; any other algorithm is refused rather than half supported.
const (
	coseKeyType   = 1  // kty, which is 2: a key with two coordinates
	coseAlgorithm = 3  // alg, which is -7: ES256
	coseCurve     = -1 // crv, which is 1: P-256
	coseX         = -2
	coseY         = -3
)

// parseCOSE reads the one CBOR map an ES256 key is: exactly those five
// entries, each once, each in the shortest form, and nothing after it. It is
// this short because it is no CBOR reader. Anything else is not such a key.
func parseCOSE(raw []byte) (x, y []byte, err error) {
	r := cborReader{raw}
	major, n, err := r.head()
	if err != nil {
		return nil, nil, err
	}
	if major != 5 || n != 5 {
		return nil, nil, errors.New("it is not a map of five entries")
	}
	want := map[int64]int64{coseKeyType: 2, coseAlgorithm: -7, coseCurve: 1}
	for range 5 {
		label, err := r.integer()
		if err != nil {
			return nil, nil, err
		}
		switch label {
		case coseKeyType, coseAlgorithm, coseCurve:
			v, err := r.integer()
			if err != nil {
				return nil, nil, err
			}
			if w, left := want[label]; !left || v != w {
				return nil, nil, fmt.Errorf("its entry %d is %d", label, v)
			}
			delete(want, label)
		case coseX, coseY:
			b, err := r.coordinate()
			if err != nil {
				return nil, nil, err
			}
			into := &x
			if label == coseY {
				into = &y
			}
			if *into != nil {
				return nil, nil, fmt.Errorf("it has entry %d twice", label)
			}
			*into = b
		default:
			return nil, nil, fmt.Errorf("it has an entry %d", label)
		}
	}
	if len(r.rest) > 0 {
		return nil, nil, errors.New("something follows it")
	}
	return x, y, nil
}

type cborReader struct{ rest []byte }

var errCBOR = errors.New("it is cut short, or not in its shortest form")

// head reads an item's major type and its argument, of one or two bytes: no
// item of such a key needs more.
func (r *cborReader) head() (major byte, n uint64, err error) {
	if len(r.rest) == 0 {
		return 0, 0, errCBOR
	}
	b := r.rest[0]
	major, low := b>>5, b&0x1f
	switch {
	case low < 24:
		r.rest = r.rest[1:]
		return major, uint64(low), nil
	case low == 24 && len(r.rest) > 1 && r.rest[1] >= 24:
		n = uint64(r.rest[1])
		r.rest = r.rest[2:]
		return major, n, nil
	}
	return 0, 0, errCBOR
}

func (r *cborReader) integer() (int64, error) {
	major, n, err := r.head()
	switch {
	case err != nil:
		return 0, err
	case major == 0:
		return int64(n), nil // #nosec G115 -- head reads at most 255
	case major == 1:
		return -1 - int64(n), nil // #nosec G115 -- as above
	}
	return 0, errors.New("a number is not one")
}

// coordinate is a byte string of 32 bytes, whole: a shorter one would be a
// second way to write the same point.
func (r *cborReader) coordinate() ([]byte, error) {
	major, n, err := r.head()
	if err != nil {
		return nil, err
	}
	if major != 2 || n != 32 || len(r.rest) < 32 {
		return nil, errors.New("a coordinate is not 32 bytes")
	}
	b := bytes.Clone(r.rest[:32])
	r.rest = r.rest[32:]
	return b, nil
}
