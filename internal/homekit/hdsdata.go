package homekit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

// The HomeKit Data Stream carries messages as a header dictionary and a
// message dictionary in Apple's tagged binary value format: one tag byte,
// then the value. This is that format for the values HDS messages use
// (dictionaries, arrays, strings, data, integers, floats, booleans, null),
// written from the behaviour HAP-NodeJS (Apache-2.0) shows on the wire, not
// from its code.
//
// Values are map[string]any, []any, string, []byte, int64, float64, bool and
// nil. The encoder also takes int and the other integer widths.

const (
	tagTrue        = 0x01
	tagFalse       = 0x02
	tagTerminator  = 0x03
	tagNull        = 0x04
	tagUUID        = 0x05
	tagDate        = 0x06
	tagMinusOne    = 0x07
	tagInt0        = 0x08 // 0x08..0x2e are 0..38 ... see intSmallMax
	tagInt8        = 0x30
	tagInt16       = 0x31
	tagInt32       = 0x32
	tagInt64       = 0x33
	tagFloat32     = 0x35
	tagFloat64     = 0x36
	tagStr0        = 0x40 // 0x40..0x60: length 0..32 in the tag
	tagStr8        = 0x61
	tagStr16       = 0x62
	tagStr32       = 0x63
	tagStr64       = 0x64
	tagStrZ        = 0x6f
	tagData0       = 0x70 // 0x70..0x90: length 0..32 in the tag
	tagData8       = 0x91
	tagData16      = 0x92
	tagData32      = 0x93
	tagData64      = 0x94
	tagDataZ       = 0x9f
	tagBackref0    = 0xa0 // 0xa0..0xcf: a value seen earlier in this message
	tagBackrefMax  = 0xcf
	tagArray0      = 0xd0 // 0xd0..0xde: count in the tag
	tagArrayZ      = 0xdf
	tagDict0       = 0xe0 // 0xe0..0xee: count in the tag
	tagDictZ       = 0xef
	intSmallMax    = 38 // tag 0x2e
	inlineMaxCount = 14
	maxDepth       = 16
)

var errTerminator = errors.New("terminator")

// hdsDecode reads one value from b and returns the rest.
func hdsDecode(b []byte) (any, []byte, error) {
	d := &hdsDecoder{b: b}
	v, err := d.value(0)
	if err != nil {
		return nil, nil, err
	}
	return v, d.b, nil
}

type hdsDecoder struct {
	b []byte
	// seen holds the scalar values read so far, in order: a back-reference
	// tag names one by its position.
	seen []any
}

func (d *hdsDecoder) take(n int) ([]byte, error) {
	if n < 0 || n > len(d.b) {
		return nil, fmt.Errorf("hds: value runs %d bytes past the end", n-len(d.b))
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v, nil
}

func (d *hdsDecoder) track(v any) (any, error) {
	d.seen = append(d.seen, v)
	return v, nil
}

func (d *hdsDecoder) uint(n int) (int, error) {
	b, err := d.take(n)
	if err != nil {
		return 0, err
	}
	var v uint64
	for i := n - 1; i >= 0; i-- {
		v = v<<8 | uint64(b[i])
	}
	if v > 1<<31 {
		return 0, errors.New("hds: length too large")
	}
	return int(v), nil
}

func (d *hdsDecoder) value(depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("hds: values nested too deep")
	}
	tagb, err := d.take(1)
	if err != nil {
		return nil, err
	}
	tag := int(tagb[0])
	switch {
	case tag == 0:
		return nil, errors.New("hds: zero tag")
	case tag == tagTrue:
		return d.track(true)
	case tag == tagFalse:
		return d.track(false)
	case tag == tagTerminator:
		return nil, errTerminator
	case tag == tagNull:
		return nil, nil
	case tag == tagUUID:
		b, err := d.take(16)
		if err != nil {
			return nil, err
		}
		return d.track(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
	case tag == tagDate:
		b, err := d.take(8)
		if err != nil {
			return nil, err
		}
		return d.track(math.Float64frombits(binary.LittleEndian.Uint64(b)))
	case tag == tagMinusOne:
		return d.track(int64(-1))
	case tag >= tagInt0 && tag <= tagInt0+intSmallMax:
		return d.track(int64(tag - tagInt0))
	case tag == tagInt8:
		b, err := d.take(1)
		if err != nil {
			return nil, err
		}
		return d.track(int64(int8(b[0])))
	case tag == tagInt16:
		b, err := d.take(2)
		if err != nil {
			return nil, err
		}
		return d.track(int64(int16(binary.LittleEndian.Uint16(b))))
	case tag == tagInt32:
		b, err := d.take(4)
		if err != nil {
			return nil, err
		}
		return d.track(int64(int32(binary.LittleEndian.Uint32(b))))
	case tag == tagInt64:
		b, err := d.take(8)
		if err != nil {
			return nil, err
		}
		return d.track(int64(binary.LittleEndian.Uint64(b)))
	case tag == tagFloat32:
		b, err := d.take(4)
		if err != nil {
			return nil, err
		}
		return d.track(float64(math.Float32frombits(binary.LittleEndian.Uint32(b))))
	case tag == tagFloat64:
		b, err := d.take(8)
		if err != nil {
			return nil, err
		}
		return d.track(math.Float64frombits(binary.LittleEndian.Uint64(b)))
	case tag >= tagStr0 && tag <= tagStr0+32:
		return d.str(tag - tagStr0)
	case tag >= tagStr8 && tag <= tagStr64:
		n, err := d.uint(1 << (tag - tagStr8))
		if err != nil {
			return nil, err
		}
		return d.str(n)
	case tag == tagStrZ:
		for i, c := range d.b {
			if c == 0 {
				s := string(d.b[:i])
				d.b = d.b[i+1:]
				return d.track(s)
			}
		}
		return nil, errors.New("hds: unterminated string")
	case tag >= tagData0 && tag <= tagData0+32:
		return d.data(tag - tagData0)
	case tag >= tagData8 && tag <= tagData64:
		n, err := d.uint(1 << (tag - tagData8))
		if err != nil {
			return nil, err
		}
		return d.data(n)
	case tag == tagDataZ:
		// Data of unknown length, in chunks ended by a terminator. No
		// controller sends it in the messages used here, so it is refused
		// rather than guessed at.
		return nil, errors.New("hds: terminated data is not supported")
	case tag >= tagBackref0 && tag <= tagBackrefMax:
		i := tag - tagBackref0
		if i >= len(d.seen) {
			return nil, fmt.Errorf("hds: back-reference %d with %d values seen", i, len(d.seen))
		}
		return d.seen[i], nil
	case tag >= tagArray0 && tag <= tagArray0+inlineMaxCount:
		out := make([]any, 0, tag-tagArray0)
		for i := 0; i < tag-tagArray0; i++ {
			v, err := d.value(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case tag == tagArrayZ:
		out := []any{}
		for {
			v, err := d.value(depth + 1)
			if errors.Is(err, errTerminator) {
				return out, nil
			}
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	case tag >= tagDict0 && tag <= tagDict0+inlineMaxCount:
		out := make(map[string]any, tag-tagDict0)
		for i := 0; i < tag-tagDict0; i++ {
			if err := d.entry(out, depth); err != nil {
				return nil, err
			}
		}
		return out, nil
	case tag == tagDictZ:
		out := map[string]any{}
		for {
			err := d.entry(out, depth)
			if errors.Is(err, errTerminator) {
				return out, nil
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return nil, fmt.Errorf("hds: unknown tag %#x", tag)
}

func (d *hdsDecoder) entry(out map[string]any, depth int) error {
	k, err := d.value(depth + 1)
	if err != nil {
		return err
	}
	key, ok := k.(string)
	if !ok {
		return fmt.Errorf("hds: dictionary key is %T, not a string", k)
	}
	v, err := d.value(depth + 1)
	if errors.Is(err, errTerminator) {
		return errors.New("hds: dictionary key without a value")
	}
	if err != nil {
		return err
	}
	out[key] = v
	return nil
}

func (d *hdsDecoder) str(n int) (any, error) {
	b, err := d.take(n)
	if err != nil {
		return nil, err
	}
	return d.track(string(b))
}

func (d *hdsDecoder) data(n int) (any, error) {
	b, err := d.take(n)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, b)
	return d.track(out)
}

// hdsEncode appends the encoding of v to dst. Back-references are never
// written, which every reader accepts.
func hdsEncode(dst []byte, v any) ([]byte, error) {
	switch v := v.(type) {
	case nil:
		return append(dst, tagNull), nil
	case bool:
		if v {
			return append(dst, tagTrue), nil
		}
		return append(dst, tagFalse), nil
	case int:
		return hdsInt(dst, int64(v)), nil
	case int8:
		return hdsInt(dst, int64(v)), nil
	case int16:
		return hdsInt(dst, int64(v)), nil
	case int32:
		return hdsInt(dst, int64(v)), nil
	case int64:
		return hdsInt(dst, v), nil
	case uint8:
		return hdsInt(dst, int64(v)), nil
	case uint16:
		return hdsInt(dst, int64(v)), nil
	case uint32:
		return hdsInt(dst, int64(v)), nil
	case float64:
		dst = append(dst, tagFloat64)
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(v)), nil
	case string:
		return hdsLen(dst, tagStr0, tagStr8, len(v), 32, v), nil
	case []byte:
		return hdsLen(dst, tagData0, tagData8, len(v), 32, string(v)), nil
	case []any:
		if len(v) <= inlineMaxCount {
			dst = append(dst, byte(tagArray0+len(v)))
		} else {
			dst = append(dst, tagArrayZ)
		}
		var err error
		for _, e := range v {
			if dst, err = hdsEncode(dst, e); err != nil {
				return nil, err
			}
		}
		if len(v) > inlineMaxCount {
			dst = append(dst, tagTerminator)
		}
		return dst, nil
	case map[string]any:
		if len(v) <= inlineMaxCount {
			dst = append(dst, byte(tagDict0+len(v)))
		} else {
			dst = append(dst, tagDictZ)
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var err error
		for _, k := range keys {
			dst = hdsLen(dst, tagStr0, tagStr8, len(k), 32, k)
			if dst, err = hdsEncode(dst, v[k]); err != nil {
				return nil, err
			}
		}
		if len(v) > inlineMaxCount {
			dst = append(dst, tagTerminator)
		}
		return dst, nil
	}
	return nil, fmt.Errorf("hds: cannot encode %T", v)
}

func hdsInt(dst []byte, n int64) []byte {
	switch {
	case n == -1:
		return append(dst, tagMinusOne)
	case n >= 0 && n <= intSmallMax:
		return append(dst, byte(tagInt0+n))
	case n >= math.MinInt8 && n <= math.MaxInt8:
		return append(dst, tagInt8, byte(n))
	case n >= math.MinInt16 && n <= math.MaxInt16:
		return binary.LittleEndian.AppendUint16(append(dst, tagInt16), uint16(n))
	case n >= math.MinInt32 && n <= math.MaxInt32:
		return binary.LittleEndian.AppendUint32(append(dst, tagInt32), uint32(n))
	}
	return binary.LittleEndian.AppendUint64(append(dst, tagInt64), uint64(n))
}

// hdsLen writes a string or data value: its length in the tag when it is
// short, else in the fewest bytes that hold it.
func hdsLen(dst []byte, inline, wide byte, n, inlineMax int, body string) []byte {
	switch {
	case n <= inlineMax:
		dst = append(dst, inline+byte(n))
	case n <= math.MaxUint8:
		dst = append(dst, wide, byte(n))
	case n <= math.MaxUint16:
		dst = binary.LittleEndian.AppendUint16(append(dst, wide+1), uint16(n))
	default:
		dst = binary.LittleEndian.AppendUint32(append(dst, wide+2), uint32(n))
	}
	return append(dst, body...)
}
