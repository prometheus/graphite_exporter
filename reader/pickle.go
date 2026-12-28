// Copyright 2026 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package reader

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file implements a decoder for the Carbon pickle protocol. A client
// sends frames made of a 4 byte big endian length followed by a Python pickle
// of a list of (path, (timestamp, value)) tuples.
//
// Python pickles can describe arbitrary object construction, so this is not a
// general unpickler. It runs only the small set of opcodes that the pickle
// module emits for lists, tuples, strings, ints and floats, rejects every
// other opcode, and checks the shape of the result at the end.
//
// All pickle protocols from 0 to 5 are accepted. Protocol 0 is the text format
// that Python 2 writes by default and that Java clients such as the Dropwizard
// metrics library produce by hand. Those clients often send the timestamp and
// the value as quoted strings, so numeric strings are accepted for both.

const (
	// MaxPickleFrameSize is the largest frame accepted from a client.
	MaxPickleFrameSize = 4 << 20

	maxPickleStack = 1 << 20
	maxPickleMemo  = 1 << 20
	maxPickleMarks = 16
	maxPicklePoint = 1 << 20

	// maxPickleTimestamp keeps timestamps in a range that converts to
	// a time without overflowing.
	maxPickleTimestamp = 1 << 53
)

var (
	// ErrPickleFrameTooLarge is returned when a frame header announces more
	// data than the caller allows. The stream cannot be resynchronized after it.
	ErrPickleFrameTooLarge = errors.New("pickle frame too large")
	// ErrPickleEmptyFrame is returned for a frame with a zero length header.
	ErrPickleEmptyFrame = errors.New("pickle frame is empty")
)

// PickledPoint is a single data point received over the pickle protocol.
type PickledPoint struct {
	Path      string
	Timestamp float64
	Value     float64
}

// ReadPickleFrame reads one length prefixed frame from r. It returns io.EOF if
// r is at a frame boundary and io.ErrUnexpectedEOF if the stream ends inside a
// frame. Memory is only allocated as the data actually arrives, so a bogus
// header cannot reserve maxSize bytes up front.
func ReadPickleFrame(r io.Reader, maxSize int) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := int64(binary.BigEndian.Uint32(header[:]))
	if size == 0 {
		return nil, ErrPickleEmptyFrame
	}
	if size > int64(maxSize) {
		return nil, fmt.Errorf("%w: %d bytes, limit is %d", ErrPickleFrameTooLarge, size, maxSize)
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, size))
	if err != nil {
		return nil, err
	}
	if n != size {
		return nil, io.ErrUnexpectedEOF
	}
	return buf.Bytes(), nil
}

// Pickle opcodes that the decoder understands.
const (
	opMark         = '('
	opStop         = '.'
	opEmptyTuple   = ')'
	opEmptyList    = ']'
	opList         = 'l'
	opAppend       = 'a'
	opAppends      = 'e'
	opTuple        = 't'
	opBinFloat     = 'G'
	opBinInt       = 'J'
	opBinInt1      = 'K'
	opBinInt2      = 'M'
	opBinString    = 'T'
	opShortBinStr  = 'U'
	opBinUnicode   = 'X'
	opBinBytes     = 'B'
	opShortBinByte = 'C'
	opBinPut       = 'q'
	opPut          = 'p'
	opGet          = 'g'
	opPop          = '0'
	opDup          = '2'
	opFloat        = 'F'
	opInt          = 'I'
	opLong         = 'L'
	opString       = 'S'
	opUnicode      = 'V'
	opLongBinPut   = 'r'
	opBinGet       = 'h'
	opLongBinGet   = 'j'
	opProto        = 0x80
	opTuple1       = 0x85
	opTuple2       = 0x86
	opTuple3       = 0x87
	opLong1        = 0x8a
	opShortBinUni  = 0x8c
	opMemoize      = 0x94
	opFrame        = 0x95
)

type pickleList struct{ items []any }

type pickleTuple []any

type pickleDecoder struct {
	data   []byte
	pos    int
	stack  []any
	marks  []int
	memo   map[uint32]any
	nextID uint32
	points int
}

// DecodePickle decodes one Carbon pickle payload into data points.
func DecodePickle(data []byte) ([]PickledPoint, error) {
	d := &pickleDecoder{data: data, memo: map[uint32]any{}}
	if err := d.run(); err != nil {
		return nil, err
	}
	return d.result()
}

func (d *pickleDecoder) take(n int) ([]byte, error) {
	if n < 0 || n > len(d.data)-d.pos {
		return nil, fmt.Errorf("truncated pickle at offset %d: need %d bytes, have %d", d.pos, n, len(d.data)-d.pos)
	}
	b := d.data[d.pos : d.pos+n]
	d.pos += n
	return b, nil
}

func (d *pickleDecoder) push(v any) error {
	if len(d.stack) >= maxPickleStack {
		return fmt.Errorf("pickle stack deeper than %d", maxPickleStack)
	}
	d.stack = append(d.stack, v)
	return nil
}

func (d *pickleDecoder) pop() (any, error) {
	n := len(d.stack)
	if n == 0 || (len(d.marks) > 0 && n <= d.marks[len(d.marks)-1]) {
		return nil, errors.New("pickle stack underflow")
	}
	v := d.stack[n-1]
	d.stack[n-1] = nil
	d.stack = d.stack[:n-1]
	return v, nil
}

// popMark removes and returns everything above the most recent mark.
func (d *pickleDecoder) popMark() ([]any, error) {
	if len(d.marks) == 0 {
		return nil, errors.New("pickle opcode needs a mark but none is set")
	}
	m := d.marks[len(d.marks)-1]
	d.marks = d.marks[:len(d.marks)-1]
	items := make([]any, len(d.stack)-m)
	copy(items, d.stack[m:])
	clear(d.stack[m:])
	d.stack = d.stack[:m]
	return items, nil
}

func (d *pickleDecoder) readLen(width int) (int, error) {
	b, err := d.take(width)
	if err != nil {
		return 0, err
	}
	switch width {
	case 1:
		return int(b[0]), nil
	case 4:
		n := binary.LittleEndian.Uint32(b)
		if n > math.MaxInt32 {
			return 0, fmt.Errorf("pickle length %d out of range", n)
		}
		return int(n), nil
	}
	return 0, fmt.Errorf("unsupported length width %d", width)
}

func (d *pickleDecoder) pushString(width int) error {
	n, err := d.readLen(width)
	if err != nil {
		return err
	}
	b, err := d.take(n)
	if err != nil {
		return err
	}
	return d.push(string(b))
}

func (d *pickleDecoder) memoPut(id uint32) error {
	if len(d.stack) == 0 {
		return errors.New("pickle memo store with empty stack")
	}
	if _, ok := d.memo[id]; !ok && len(d.memo) >= maxPickleMemo {
		return fmt.Errorf("pickle memo larger than %d entries", maxPickleMemo)
	}
	d.memo[id] = d.stack[len(d.stack)-1]
	return nil
}

func (d *pickleDecoder) memoGet(id uint32) error {
	v, ok := d.memo[id]
	if !ok {
		return fmt.Errorf("pickle memo get of unknown index %d", id)
	}
	return d.push(v)
}

func (d *pickleDecoder) makeTuple(n int) error {
	if n > len(d.stack) || (len(d.marks) > 0 && len(d.stack)-n < d.marks[len(d.marks)-1]) {
		return errors.New("pickle stack underflow")
	}
	t := make(pickleTuple, n)
	copy(t, d.stack[len(d.stack)-n:])
	clear(d.stack[len(d.stack)-n:])
	d.stack = d.stack[:len(d.stack)-n]
	return d.push(t)
}

func (d *pickleDecoder) appendTo(items []any) error {
	if len(d.stack) == 0 {
		return errors.New("pickle append with empty stack")
	}
	l, ok := d.stack[len(d.stack)-1].(*pickleList)
	if !ok {
		return errors.New("pickle append to something that is not a list")
	}
	if d.points += len(items); d.points > maxPicklePoint {
		return fmt.Errorf("pickle holds more than %d list items", maxPicklePoint)
	}
	l.items = append(l.items, items...)
	return nil
}

func (d *pickleDecoder) run() error {
	// Protocols 0 and 1 have no header. From protocol 2 on, the pickle starts
	// with a PROTO opcode.
	if len(d.data) > 0 && d.data[0] == opProto {
		hdr, err := d.take(2)
		if err != nil {
			return err
		}
		if hdr[1] < 2 || hdr[1] > 5 {
			return fmt.Errorf("unsupported pickle protocol %d", hdr[1])
		}
	}
	for {
		opb, err := d.take(1)
		if err != nil {
			return err
		}
		op := opb[0]
		switch op {
		case opStop:
			if d.pos != len(d.data) {
				return fmt.Errorf("%d unexpected bytes after pickle STOP", len(d.data)-d.pos)
			}
			return nil
		case opFrame:
			b, err := d.take(8)
			if err != nil {
				return err
			}
			if n := binary.LittleEndian.Uint64(b); n > uint64(len(d.data)-d.pos) {
				return fmt.Errorf("pickle frame of %d bytes exceeds the remaining %d", n, len(d.data)-d.pos)
			}
		case opMark:
			if len(d.marks) >= maxPickleMarks {
				return fmt.Errorf("more than %d nested pickle marks", maxPickleMarks)
			}
			d.marks = append(d.marks, len(d.stack))
		case opEmptyList:
			err = d.push(&pickleList{})
		case opList:
			var items []any
			if items, err = d.popMark(); err == nil {
				if d.points += len(items); d.points > maxPicklePoint {
					return fmt.Errorf("pickle holds more than %d list items", maxPicklePoint)
				}
				err = d.push(&pickleList{items: items})
			}
		case opAppend:
			var v any
			if v, err = d.pop(); err == nil {
				err = d.appendTo([]any{v})
			}
		case opAppends:
			var items []any
			if items, err = d.popMark(); err == nil {
				err = d.appendTo(items)
			}
		case opEmptyTuple:
			err = d.push(pickleTuple{})
		case opTuple:
			var items []any
			if items, err = d.popMark(); err == nil {
				err = d.push(pickleTuple(items))
			}
		case opTuple1:
			err = d.makeTuple(1)
		case opTuple2:
			err = d.makeTuple(2)
		case opTuple3:
			err = d.makeTuple(3)
		case opShortBinUni, opShortBinStr, opShortBinByte:
			err = d.pushString(1)
		case opBinUnicode, opBinString, opBinBytes:
			err = d.pushString(4)
		case opBinFloat:
			var b []byte
			if b, err = d.take(8); err == nil {
				err = d.push(math.Float64frombits(binary.BigEndian.Uint64(b)))
			}
		case opBinInt:
			var b []byte
			if b, err = d.take(4); err == nil {
				err = d.push(int64(int32(binary.LittleEndian.Uint32(b))))
			}
		case opBinInt1:
			var b []byte
			if b, err = d.take(1); err == nil {
				err = d.push(int64(b[0]))
			}
		case opBinInt2:
			var b []byte
			if b, err = d.take(2); err == nil {
				err = d.push(int64(binary.LittleEndian.Uint16(b)))
			}
		case opLong1:
			err = d.pushLong1()
		case opInt, opLong, opFloat, opString, opUnicode:
			err = d.pushTextValue(op)
		case opPut, opGet:
			err = d.textMemo(op)
		case opPop:
			_, err = d.pop()
		case opDup:
			if len(d.stack) == 0 || (len(d.marks) > 0 && len(d.stack) <= d.marks[len(d.marks)-1]) {
				return errors.New("pickle stack underflow")
			}
			err = d.push(d.stack[len(d.stack)-1])
		case opMemoize:
			err = d.memoPut(d.nextID)
			d.nextID++
		case opBinPut, opBinGet:
			var n int
			if n, err = d.readLen(1); err == nil {
				if op == opBinPut {
					err = d.memoPut(uint32(n))
				} else {
					err = d.memoGet(uint32(n))
				}
			}
		case opLongBinPut, opLongBinGet:
			var n int
			if n, err = d.readLen(4); err == nil {
				if op == opLongBinPut {
					err = d.memoPut(uint32(n))
				} else {
					err = d.memoGet(uint32(n))
				}
			}
		default:
			return fmt.Errorf("unsupported pickle opcode 0x%02x at offset %d", op, d.pos-1)
		}
		if err != nil {
			return err
		}
	}
}

// readLine returns the bytes up to the next newline, which is consumed.
func (d *pickleDecoder) readLine() (string, error) {
	i := bytes.IndexByte(d.data[d.pos:], '\n')
	if i < 0 {
		return "", fmt.Errorf("truncated pickle at offset %d: line has no newline", d.pos)
	}
	line := string(d.data[d.pos : d.pos+i])
	d.pos += i + 1
	return line, nil
}

// pushTextValue handles the line based opcodes of protocol 0.
func (d *pickleDecoder) pushTextValue(op byte) error {
	line, err := d.readLine()
	if err != nil {
		return err
	}
	switch op {
	case opInt:
		// A protocol 0 INT also encodes the booleans as 00 and 01.
		switch line {
		case "00":
			return d.push(int64(0))
		case "01":
			return d.push(int64(1))
		}
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid pickle integer %q", line)
		}
		return d.push(n)
	case opLong:
		n, err := strconv.ParseInt(strings.TrimSuffix(line, "L"), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid pickle long %q", line)
		}
		return d.push(n)
	case opFloat:
		f, err := strconv.ParseFloat(line, 64)
		if err != nil {
			return fmt.Errorf("invalid pickle float %q", line)
		}
		return d.push(f)
	case opString:
		s, err := unquotePickleString(line)
		if err != nil {
			return err
		}
		return d.push(s)
	default:
		s, err := decodeRawUnicodeEscape(line)
		if err != nil {
			return err
		}
		return d.push(s)
	}
}

// textMemo handles PUT and GET, whose memo index is written as decimal text.
func (d *pickleDecoder) textMemo(op byte) error {
	line, err := d.readLine()
	if err != nil {
		return err
	}
	n, err := strconv.ParseUint(line, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid pickle memo index %q", line)
	}
	if op == opPut {
		return d.memoPut(uint32(n))
	}
	return d.memoGet(uint32(n))
}

// unquotePickleString decodes the argument of a protocol 0 STRING opcode: text
// in single or double quotes with Python string escapes.
func unquotePickleString(line string) (string, error) {
	if len(line) < 2 || (line[0] != '\'' && line[0] != '"') || line[len(line)-1] != line[0] {
		return "", fmt.Errorf("pickle string %q is not quoted", line)
	}
	body := line[1 : len(line)-1]
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' {
			out.WriteByte(c)
			continue
		}
		i++
		if i >= len(body) {
			return "", errors.New("pickle string ends in a lone backslash")
		}
		switch e := body[i]; e {
		case '\\', '\'', '"':
			out.WriteByte(e)
		case 'a':
			out.WriteByte('\a')
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'v':
			out.WriteByte('\v')
		case 'x':
			if i+2 >= len(body) {
				return "", errors.New("pickle string has a truncated hex escape")
			}
			n, err := strconv.ParseUint(body[i+1:i+3], 16, 8)
			if err != nil {
				return "", errors.New("pickle string has an invalid hex escape")
			}
			out.WriteByte(byte(n))
			i += 2
		case '0', '1', '2', '3', '4', '5', '6', '7':
			end := i + 1
			for end < len(body) && end < i+3 && body[end] >= '0' && body[end] <= '7' {
				end++
			}
			n, _ := strconv.ParseUint(body[i:end], 8, 16)
			out.WriteByte(byte(n))
			i = end - 1
		case '\n':
			// A backslash before a newline continues the line.
		default:
			out.WriteByte('\\')
			out.WriteByte(e)
		}
	}
	return out.String(), nil
}

// decodeRawUnicodeEscape decodes the argument of a protocol 0 UNICODE opcode.
// A byte stands for the code point with the same value, and \uXXXX and
// \UXXXXXXXX write the others.
func decodeRawUnicodeEscape(line string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\\' && i+1 < len(line) && (line[i+1] == 'u' || line[i+1] == 'U') {
			width := 4
			if line[i+1] == 'U' {
				width = 8
			}
			if i+2+width > len(line) {
				return "", errors.New("pickle unicode string has a truncated escape")
			}
			n, err := strconv.ParseUint(line[i+2:i+2+width], 16, 32)
			if err != nil || !utf8.ValidRune(rune(n)) {
				return "", errors.New("pickle unicode string has an invalid escape")
			}
			out.WriteRune(rune(n))
			i += 1 + width
			continue
		}
		out.WriteRune(rune(c))
	}
	return out.String(), nil
}

// pushLong1 decodes a little endian two's complement integer of up to 8 bytes.
func (d *pickleDecoder) pushLong1() error {
	n, err := d.readLen(1)
	if err != nil {
		return err
	}
	if n > 8 {
		return fmt.Errorf("pickle integer of %d bytes does not fit in 64 bits", n)
	}
	b, err := d.take(n)
	if err != nil {
		return err
	}
	var u uint64
	for i := n - 1; i >= 0; i-- {
		u = u<<8 | uint64(b[i])
	}
	if n > 0 && n < 8 && b[n-1]&0x80 != 0 {
		u |= ^uint64(0) << (8 * uint(n))
	}
	return d.push(int64(u))
}

func pickleNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case string:
		// Java clients write the numbers as quoted strings.
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

// result checks that the decoded object is a list of (path, (timestamp, value)).
func (d *pickleDecoder) result() ([]PickledPoint, error) {
	if len(d.stack) != 1 || len(d.marks) != 0 {
		return nil, fmt.Errorf("pickle ended with %d objects and %d marks on the stack, want a single list", len(d.stack), len(d.marks))
	}
	l, ok := d.stack[0].(*pickleList)
	if !ok {
		return nil, errors.New("pickle does not contain a list")
	}
	points := make([]PickledPoint, 0, len(l.items))
	for i, item := range l.items {
		t, ok := item.(pickleTuple)
		if !ok || len(t) != 2 {
			return nil, fmt.Errorf("list item %d is not a (path, (timestamp, value)) tuple", i)
		}
		path, ok := t[0].(string)
		if !ok || !utf8.ValidString(path) {
			return nil, fmt.Errorf("list item %d has a path that is not valid UTF-8 text", i)
		}
		tv, ok := t[1].(pickleTuple)
		if !ok || len(tv) != 2 {
			return nil, fmt.Errorf("list item %d does not hold a (timestamp, value) pair", i)
		}
		ts, ok1 := pickleNumber(tv[0])
		val, ok2 := pickleNumber(tv[1])
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("list item %d has a non numeric timestamp or value", i)
		}
		if math.IsNaN(ts) || math.IsInf(ts, 0) {
			return nil, fmt.Errorf("list item %d has a timestamp that is not finite", i)
		}
		if math.Abs(ts) > maxPickleTimestamp {
			return nil, fmt.Errorf("list item %d has a timestamp that is out of range", i)
		}
		points = append(points, PickledPoint{Path: path, Timestamp: ts, Value: val})
	}
	return points, nil
}
