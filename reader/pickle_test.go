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
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The golden fixtures below were generated with CPython 3, where data is
//
//	[("a.b.c", (1700000000, 1.5)), ("d.e;tag=x", (1700000001.25, 42)),
//	 ("big.val", (1700000002, 2**40))]
//
// and each fixture is
//
//	python3 -c 'import pickle,sys; sys.stdout.write(pickle.dumps(data, protocol=N).hex())'
//
// for N = 2, 3, 4 and 5. Protocols 0 and 1 are in the same way, with N = 0 and 1.
const (
	// Protocol 0 is text. Python 2 writes this by default.
	goldenProto0 = "(lp0\n(Va.b.c\np1\n(I1700000000\nF1.5\ntp2\ntp3\na(Vd.e;tag=x\np4\n(F1700000001.25\nI42\ntp5\ntp6\na(Vbig.val\np7\n(I1700000002\nL1099511627776L\ntp8\ntp9\na."
	goldenProto1 = "5d710028285805000000612e622e637101284a00f15365473ff8000000000000747102747103285809000000642e653b7461673d787104284741d954fc405000004b2a7471057471062858070000006269672e76616c7107284a02f153654c313039393531313632373737364c0a747108747109652e"

	goldenProto2 = "80025d7100285805000000612e622e6371014a00f15365473ff80000000000008671028671035809000000642e653b7461673d7871044741d954fc405000004b2a86710586710658070000006269672e76616c71074a02f153658a06000000000001867108867109652e"
	goldenProto3 = "80035d7100285805000000612e622e6371014a00f15365473ff80000000000008671028671035809000000642e653b7461673d7871044741d954fc405000004b2a86710586710658070000006269672e76616c71074a02f153658a06000000000001867108867109652e"
	goldenProto4 = "80049555000000000000005d94288c05612e622e63944a00f15365473ff8000000000000869486948c09642e653b7461673d78944741d954fc405000004b2a869486948c076269672e76616c944a02f153658a0600000000000186948694652e"
	goldenProto5 = "80059555000000000000005d94288c05612e622e63944a00f15365473ff8000000000000869486948c09642e653b7461673d78944741d954fc405000004b2a869486948c076269672e76616c944a02f153658a0600000000000186948694652e"

	// pickle.dumps([], protocol=2)
	goldenEmpty = "80025d71002e"
	// pickle.dumps([("neg", (1700000000, -5)), ("l", (1700000000, 70000))], protocol=2)
	goldenInts = "80025d71002858030000006e656771014a00f153654afbffffff86710286710358010000006c71044a00f153654a70110100867105867106652e"
)

var goldenPoints = []PickledPoint{
	{Path: "a.b.c", Timestamp: 1700000000, Value: 1.5},
	{Path: "d.e;tag=x", Timestamp: 1700000001.25, Value: 42},
	{Path: "big.val", Timestamp: 1700000002, Value: 1 << 40},
}

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func TestDecodePickleGolden(t *testing.T) {
	for name, fixture := range map[string][]byte{
		"protocol 0": []byte(goldenProto0),
		"protocol 1": mustHex(t, goldenProto1),
		"protocol 2": mustHex(t, goldenProto2),
		"protocol 3": mustHex(t, goldenProto3),
		"protocol 4": mustHex(t, goldenProto4),
		"protocol 5": mustHex(t, goldenProto5),
	} {
		t.Run(name, func(t *testing.T) {
			points, err := DecodePickle(fixture)
			require.NoError(t, err)
			require.Equal(t, goldenPoints, points)
		})
	}

	t.Run("empty list", func(t *testing.T) {
		points, err := DecodePickle(mustHex(t, goldenEmpty))
		require.NoError(t, err)
		require.Empty(t, points)
	})

	t.Run("negative and 16 bit ints", func(t *testing.T) {
		points, err := DecodePickle(mustHex(t, goldenInts))
		require.NoError(t, err)
		require.Equal(t, []PickledPoint{
			{Path: "neg", Timestamp: 1700000000, Value: -5},
			{Path: "l", Timestamp: 1700000000, Value: 70000},
		}, points)
	})
}

// pickleBuilder assembles pickles by hand, so tests can produce the opcodes
// that Python 2 emits and corrupt them in targeted ways.
type pickleBuilder struct{ bytes.Buffer }

func (b *pickleBuilder) op(ops ...byte) *pickleBuilder { b.Write(ops); return b }

func (b *pickleBuilder) shortStr(op byte, s string) *pickleBuilder {
	b.WriteByte(op)
	b.WriteByte(byte(len(s)))
	b.WriteString(s)
	return b
}

func (b *pickleBuilder) longStr(op byte, s string) *pickleBuilder {
	b.WriteByte(op)
	_ = binary.Write(b, binary.LittleEndian, uint32(len(s)))
	b.WriteString(s)
	return b
}

func (b *pickleBuilder) float(f float64) *pickleBuilder {
	b.WriteByte('G')
	_ = binary.Write(b, binary.BigEndian, math.Float64bits(f))
	return b
}

func (b *pickleBuilder) int32(i int32) *pickleBuilder {
	b.WriteByte('J')
	_ = binary.Write(b, binary.LittleEndian, i)
	return b
}

// point appends a (path, (timestamp, value)) tuple using the given string opcode.
func (b *pickleBuilder) point(strOp byte, path string, ts int32, value float64) *pickleBuilder {
	b.shortStr(strOp, path).int32(ts).float(value).op(opTuple2, opTuple2)
	return b
}

func (b *pickleBuilder) listOf(build func(*pickleBuilder)) *pickleBuilder {
	b.op(opProto, 2, opEmptyList, opMark)
	build(b)
	b.op(opAppends, opStop)
	return b
}

func TestDecodePickleStringOpcodes(t *testing.T) {
	longPath := strings.Repeat("x", 300)
	tests := map[string]struct {
		build func(*pickleBuilder)
		want  []PickledPoint
	}{
		"python 2 SHORT_BINSTRING": {
			build: func(b *pickleBuilder) { b.point(opShortBinStr, "py2.str", 100, 1) },
			want:  []PickledPoint{{Path: "py2.str", Timestamp: 100, Value: 1}},
		},
		"python 2 BINSTRING": {
			build: func(b *pickleBuilder) {
				b.longStr(opBinString, longPath).int32(100).float(2).op(opTuple2, opTuple2)
			},
			want: []PickledPoint{{Path: longPath, Timestamp: 100, Value: 2}},
		},
		"BINUNICODE": {
			build: func(b *pickleBuilder) {
				b.longStr(opBinUnicode, "café").int32(5).float(3).op(opTuple2, opTuple2)
			},
			want: []PickledPoint{{Path: "café", Timestamp: 5, Value: 3}},
		},
		"BINBYTES": {
			build: func(b *pickleBuilder) {
				b.longStr(opBinBytes, "bytes.path").int32(5).float(4).op(opTuple2, opTuple2)
			},
			want: []PickledPoint{{Path: "bytes.path", Timestamp: 5, Value: 4}},
		},
		"SHORT_BINBYTES": {
			build: func(b *pickleBuilder) { b.point(opShortBinByte, "short.bytes", 5, 5) },
			want:  []PickledPoint{{Path: "short.bytes", Timestamp: 5, Value: 5}},
		},
		"SHORT_BINUNICODE": {
			build: func(b *pickleBuilder) { b.point(opShortBinUni, "short.uni", 5, 6) },
			want:  []PickledPoint{{Path: "short.uni", Timestamp: 5, Value: 6}},
		},
		"special floats": {
			build: func(b *pickleBuilder) { b.point(opShortBinUni, "inf", 5, math.Inf(1)) },
			want:  []PickledPoint{{Path: "inf", Timestamp: 5, Value: math.Inf(1)}},
		},
		"LIST with MARK": {
			build: nil,
			want:  []PickledPoint{{Path: "p", Timestamp: 7, Value: 8}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			b := &pickleBuilder{}
			if tc.build == nil {
				b.op(opProto, 2, opMark).point(opShortBinUni, "p", 7, 8).op(opList, opStop)
			} else {
				b.listOf(tc.build)
			}
			points, err := DecodePickle(b.Bytes())
			require.NoError(t, err)
			require.Equal(t, tc.want, points)
		})
	}
}

func TestDecodePickleAppendAndMemo(t *testing.T) {
	t.Run("single APPEND", func(t *testing.T) {
		b := &pickleBuilder{}
		b.op(opProto, 2, opEmptyList).point(opShortBinUni, "one", 1, 2).op(opAppend, opStop)
		points, err := DecodePickle(b.Bytes())
		require.NoError(t, err)
		require.Equal(t, []PickledPoint{{Path: "one", Timestamp: 1, Value: 2}}, points)
	})

	t.Run("reused memoized path and long memo opcodes", func(t *testing.T) {
		b := &pickleBuilder{}
		b.op(opProto, 4, opEmptyList, opMark)
		b.shortStr(opShortBinUni, "shared").op(opMemoize).int32(1).float(1).op(opTuple2, opTuple2)
		b.op(opBinGet, 0).int32(2).float(2).op(opTuple2, opTuple2)
		b.shortStr(opShortBinUni, "other").op(opLongBinPut, 9, 0, 0, 0).int32(3).float(3).op(opTuple2, opTuple2)
		b.op(opLongBinGet, 9, 0, 0, 0).int32(4).float(4).op(opTuple2, opTuple2)
		b.op(opAppends, opStop)
		points, err := DecodePickle(b.Bytes())
		require.NoError(t, err)
		require.Equal(t, []PickledPoint{
			{Path: "shared", Timestamp: 1, Value: 1},
			{Path: "shared", Timestamp: 2, Value: 2},
			{Path: "other", Timestamp: 3, Value: 3},
			{Path: "other", Timestamp: 4, Value: 4},
		}, points)
	})

	t.Run("FRAME header is accepted", func(t *testing.T) {
		b := &pickleBuilder{}
		b.op(opProto, 4)
		body := &pickleBuilder{}
		body.op(opEmptyList, opMark).point(opShortBinUni, "f", 1, 1).op(opAppends, opStop)
		b.op(opFrame)
		_ = binary.Write(b, binary.LittleEndian, uint64(body.Len()))
		b.Write(body.Bytes())
		points, err := DecodePickle(b.Bytes())
		require.NoError(t, err)
		require.Len(t, points, 1)
	})
}

func TestDecodePickleLong1(t *testing.T) {
	tests := map[string]struct {
		encoded []byte
		want    float64
	}{
		"zero length":       {[]byte{opLong1, 0}, 0},
		"one byte":          {[]byte{opLong1, 1, 0x7f}, 127},
		"one byte negative": {[]byte{opLong1, 1, 0xff}, -1},
		"five bytes":        {[]byte{opLong1, 5, 0x00, 0x00, 0x00, 0x00, 0x01}, 1 << 32},
		"six bytes":         {[]byte{opLong1, 6, 0, 0, 0, 0, 0, 1}, 1 << 40},
		"eight bytes":       {[]byte{opLong1, 8, 1, 0, 0, 0, 0, 0, 0, 0}, 1},
		"negative 16 bit":   {[]byte{opLong1, 2, 0x00, 0x80}, -32768},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			b := &pickleBuilder{}
			b.op(opProto, 2, opEmptyList, opMark).shortStr(opShortBinUni, "n").op(tc.encoded...).float(0).op(opTuple2, opTuple2)
			b.op(opAppends, opStop)
			points, err := DecodePickle(b.Bytes())
			require.NoError(t, err)
			require.Len(t, points, 1)
			require.Equal(t, tc.want, points[0].Timestamp)
		})
	}
}

func TestDecodePickleInt1Int2(t *testing.T) {
	b := &pickleBuilder{}
	b.op(opProto, 2, opEmptyList, opMark)
	b.shortStr(opShortBinUni, "a").op(opBinInt1, 200, opBinInt2, 0x34, 0x12, opTuple2, opTuple2)
	b.op(opAppends, opStop)
	points, err := DecodePickle(b.Bytes())
	require.NoError(t, err)
	require.Equal(t, []PickledPoint{{Path: "a", Timestamp: 200, Value: 0x1234}}, points)
}

// stub returns a pickle with one valid point whose pieces can be swapped.
func wrap(parts ...[]byte) []byte {
	out := []byte{opProto, 2}
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestDecodePickleRejects(t *testing.T) {
	validPoint := (&pickleBuilder{}).point(opShortBinUni, "a", 1, 1).Bytes()
	listStart := []byte{opEmptyList, opMark}
	listEnd := []byte{opAppends, opStop}

	tests := map[string]struct {
		data []byte
		want string
	}{
		"empty input":       {nil, "truncated"},
		"protocol 6":        {[]byte{opProto, 6, opEmptyList, opStop}, "unsupported pickle protocol 6"},
		"protocol 1":        {[]byte{opProto, 1, opEmptyList, opStop}, "unsupported pickle protocol 1"},
		"PROTO mid stream":  {[]byte{opEmptyList, opProto, 2, opStop}, "unsupported pickle opcode 0x80"},
		"INT not a number":  {[]byte("(lI12x\n."), "invalid pickle integer"},
		"LONG too large":    {[]byte("(lL99999999999999999999L\n."), "invalid pickle long"},
		"FLOAT not number":  {[]byte("(lFabc\n."), "invalid pickle float"},
		"STRING unquoted":   {[]byte("(lSabc\n."), "not quoted"},
		"STRING mismatch":   {[]byte("(lS'abc\"\n."), "not quoted"},
		"STRING bad hex":    {[]byte("(lS'a\\xZZ'\n."), "invalid hex escape"},
		"STRING short hex":  {[]byte("(lS'a\\x4'\n."), "truncated hex escape"},
		"STRING lone slash": {[]byte("(lS'a\\'\n."), "lone backslash"},
		"UNICODE short \\u": {[]byte("(lV\\u12\n."), "truncated escape"},
		"UNICODE bad \\u":   {[]byte("(lV\\uZZZZ\n."), "invalid escape"},
		"UNICODE surrogate": {[]byte("(lV\\ud800\n."), "invalid escape"},
		"UNICODE too big":   {[]byte("(lV\\U00110000\n."), "invalid escape"},
		"line without LF":   {[]byte("(lI12"), "no newline"},
		"PUT negative":      {[]byte("(lp-1\n."), "invalid pickle memo index"},
		"PUT empty stack":   {[]byte("p0\n."), "empty stack"},
		"GET unknown":       {[]byte("g7\n."), "unknown index"},
		"POP empty":         {[]byte("0."), "underflow"},
		"DUP empty":         {[]byte("2."), "underflow"},
		"timestamp too large": {
			[]byte("(l(Va\n(F1e300\nI1\ntt" + "a."), "out of range",
		},
		"GLOBAL":           {wrap([]byte("cos\nsystem\n"), []byte{opStop}), "unsupported pickle opcode 0x63"},
		"REDUCE":           {wrap(listStart, []byte{'R'}), "unsupported pickle opcode 0x52"},
		"NONE":             {wrap([]byte{'N', opStop}), "unsupported pickle opcode 0x4e"},
		"BUILD":            {wrap([]byte{opEmptyList, 'b', opStop}), "unsupported pickle opcode 0x62"},
		"STACK_GLOBAL":     {wrap([]byte{0x93}), "unsupported pickle opcode 0x93"},
		"NEWOBJ":           {wrap([]byte{0x81}), "unsupported pickle opcode 0x81"},
		"EXT1":             {wrap([]byte{0x82, 1}), "unsupported pickle opcode 0x82"},
		"PERSID":           {wrap([]byte("P0\n")), "unsupported pickle opcode 0x50"},
		"BINPERSID":        {wrap([]byte{'Q'}), "unsupported pickle opcode 0x51"},
		"DICT":             {wrap([]byte{'}', opStop}), "unsupported pickle opcode 0x7d"},
		"NEWTRUE":          {wrap([]byte{0x88}), "unsupported pickle opcode 0x88"},
		"BINUNICODE8":      {wrap([]byte{0x8d, 1, 0, 0, 0, 0, 0, 0, 0, 'a'}), "unsupported pickle opcode 0x8d"},
		"trailing bytes":   {wrap(listStart, validPoint, listEnd, []byte{0}), "unexpected bytes after"},
		"no STOP":          {wrap(listStart, validPoint, []byte{opAppends}), "truncated"},
		"APPENDS no mark":  {wrap([]byte{opEmptyList, opAppends, opStop}), "mark"},
		"TUPLE no mark":    {wrap([]byte{opTuple, opStop}), "mark"},
		"LIST no mark":     {wrap([]byte{opList, opStop}), "mark"},
		"APPEND empty":     {wrap([]byte{opAppend, opStop}), "underflow"},
		"APPEND to tuple":  {wrap([]byte{opEmptyTuple, opEmptyTuple, opAppend, opStop}), "not a list"},
		"APPENDS to tuple": {wrap([]byte{opEmptyTuple, opMark, opAppends, opStop}), "not a list"},
		"TUPLE2 underflow": {wrap([]byte{opEmptyList, opTuple2, opStop}), "underflow"},
		"TUPLE past mark": {
			wrap([]byte{opEmptyList, opMark, opEmptyList, opTuple2, opStop}), "underflow",
		},
		"pop past mark":       {wrap([]byte{opEmptyList, opMark, opAppend, opStop}), "underflow"},
		"memo get unknown":    {wrap([]byte{opBinGet, 3, opStop}), "unknown index"},
		"memo put empty":      {wrap([]byte{opBinPut, 0, opStop}), "empty stack"},
		"memoize empty":       {wrap([]byte{opMemoize, opStop}), "empty stack"},
		"LONG1 too wide":      {wrap([]byte{opLong1, 9, 1, 2, 3, 4, 5, 6, 7, 8, 9}), "does not fit"},
		"truncated BINFLOAT":  {wrap([]byte{opBinFloat, 1, 2}), "truncated"},
		"truncated BININT":    {wrap([]byte{opBinInt, 1}), "truncated"},
		"string overruns":     {wrap([]byte{opShortBinUni, 10, 'a'}), "truncated"},
		"huge BINUNICODE":     {wrap([]byte{opBinUnicode, 0xff, 0xff, 0xff, 0xff}), "out of range"},
		"negative BINSTRING":  {wrap([]byte{opBinString, 0xff, 0xff, 0xff, 0xff}), "out of range"},
		"FRAME overruns":      {wrap([]byte{opFrame, 0xff, 0, 0, 0, 0, 0, 0, 0}), "exceeds"},
		"truncated FRAME":     {wrap([]byte{opFrame, 1}), "truncated"},
		"result is a tuple":   {wrap([]byte{opEmptyTuple, opStop}), "does not contain a list"},
		"two results":         {wrap([]byte{opEmptyList, opEmptyList, opStop}), "want a single list"},
		"no result":           {wrap([]byte{opStop}), "want a single list"},
		"unclosed mark":       {wrap([]byte{opMark, opEmptyList, opStop}), "want a single list"},
		"item is not a tuple": {wrap(listStart, []byte{opEmptyList}, listEnd), "not a (path"},
		"tuple of one":        {wrap(listStart, []byte{opShortBinUni, 1, 'a', opTuple1}, listEnd), "not a (path"},
		"tuple of three":      {wrap(listStart, []byte{opEmptyTuple, opEmptyTuple, opEmptyTuple, opTuple3}, listEnd), "not a (path"},
		"path is a number":    {wrap(listStart, (&pickleBuilder{}).int32(1).int32(1).float(1).op(opTuple2, opTuple2).Bytes(), listEnd), "path that is not"},
		"path is not UTF-8":   {wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinStr, "\xff\xfe").int32(1).float(1).op(opTuple2, opTuple2).Bytes(), listEnd), "UTF-8"},
		"inner not a tuple":   {wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinUni, "a").int32(1).op(opTuple2).Bytes(), listEnd), "(timestamp, value)"},
		"inner of three": {
			wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinUni, "a").int32(1).float(1).int32(1).op(opTuple3, opTuple2).Bytes(), listEnd),
			"(timestamp, value)",
		},
		"string timestamp not a number": {
			wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinUni, "a").shortStr(opShortBinUni, "soon").int32(1).op(opTuple2, opTuple2).Bytes(), listEnd),
			"non numeric",
		},
		"string value": {
			wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinUni, "a").int32(1).shortStr(opShortBinUni, "x").op(opTuple2, opTuple2).Bytes(), listEnd),
			"non numeric",
		},
		"NaN timestamp": {
			wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinUni, "a").float(math.NaN()).float(1).op(opTuple2, opTuple2).Bytes(), listEnd),
			"not finite",
		},
		"infinite timestamp": {
			wrap(listStart, (&pickleBuilder{}).shortStr(opShortBinUni, "a").float(math.Inf(-1)).float(1).op(opTuple2, opTuple2).Bytes(), listEnd),
			"not finite",
		},
		"list contains itself": {
			wrap([]byte{opEmptyList, opBinPut, 0, opBinGet, 0, opAppend, opStop}), "not a (path",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			points, err := DecodePickle(tc.data)
			require.Error(t, err)
			require.Nil(t, points)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestDecodePickleProtocol0(t *testing.T) {
	t.Run("bare list, no memo", func(t *testing.T) {
		points, err := DecodePickle([]byte("(l(Va\n(I1700000000\nI5\ntta."))
		require.NoError(t, err)
		require.Equal(t, []PickledPoint{{Path: "a", Timestamp: 1700000000, Value: 5}}, points)
	})

	// Apache Druid and other Java clients use the Dropwizard metrics library,
	// which writes the pickle by hand: STRING for the path, LONG for the
	// timestamp and a STRING with the value in quotes.
	t.Run("Dropwizard style", func(t *testing.T) {
		data := []byte("(l(S'servers.web1.requests'\n(L1700000000L\nS'42.5'\ntta(S'servers.web2.requests'\n(L1700000001L\nS'-3'\ntta.")
		points, err := DecodePickle(data)
		require.NoError(t, err)
		require.Equal(t, []PickledPoint{
			{Path: "servers.web1.requests", Timestamp: 1700000000, Value: 42.5},
			{Path: "servers.web2.requests", Timestamp: 1700000001, Value: -3},
		}, points)
	})

	t.Run("STRING escapes", func(t *testing.T) {
		data := []byte(`(l(S"it's\x41\101\t\\ \q"` + "\n" + `(I1` + "\n" + `I1` + "\n" + `tta.`)
		points, err := DecodePickle(data)
		require.NoError(t, err)
		require.Equal(t, "it'sAA\t\\ \\q", points[0].Path)
	})

	// pickle.dumps([("\xe9\n\\ \u20ac", (1, 1))], protocol=0)
	t.Run("UNICODE escapes", func(t *testing.T) {
		data := []byte("(lp0\n(V\xe9\\u000a\\u005c \\u20ac\np1\n(I1\nI1\ntp2\ntp3\na.")
		points, err := DecodePickle(data)
		require.NoError(t, err)
		require.Equal(t, "\u00e9\n\\ \u20ac", points[0].Path)
	})

	t.Run("bool and POP and DUP", func(t *testing.T) {
		// DUP the list, append a point to the copy, which is the same list, and POP the extra reference.
		data := []byte("(l2(Va\n(I1\nI01\ntta0.")
		points, err := DecodePickle(data)
		require.NoError(t, err)
		require.Equal(t, []PickledPoint{{Path: "a", Timestamp: 1, Value: 1}}, points)
	})

	t.Run("non finite values are kept", func(t *testing.T) {
		points, err := DecodePickle([]byte("(l(Va\n(I1\nFinf\ntta."))
		require.NoError(t, err)
		require.True(t, math.IsInf(points[0].Value, 1))
	})

	t.Run("string timestamp", func(t *testing.T) {
		points, err := DecodePickle([]byte("(l(Va\n(S'1700000000.5'\nS'1'\ntta."))
		require.NoError(t, err)
		require.Equal(t, 1700000000.5, points[0].Timestamp)
	})
}

func TestDecodePickleLimits(t *testing.T) {
	t.Run("too many marks", func(t *testing.T) {
		data := append([]byte{opProto, 2}, bytes.Repeat([]byte{opMark}, maxPickleMarks+1)...)
		_, err := DecodePickle(data)
		require.ErrorContains(t, err, "nested pickle marks")
	})

	t.Run("stack depth", func(t *testing.T) {
		data := append([]byte{opProto, 2}, bytes.Repeat([]byte{opEmptyTuple}, maxPickleStack+1)...)
		_, err := DecodePickle(data)
		require.ErrorContains(t, err, "stack deeper")
	})

	t.Run("memo size", func(t *testing.T) {
		b := &pickleBuilder{}
		b.op(opProto, 4, opEmptyTuple)
		for range maxPickleMemo + 1 {
			b.op(opMemoize)
		}
		// Every MEMOIZE stores under a fresh index, so the cap is reached.
		_, err := DecodePickle(b.Bytes())
		require.ErrorContains(t, err, "memo larger")
	})

	t.Run("list length across batches", func(t *testing.T) {
		b := &pickleBuilder{}
		b.op(opProto, 2, opEmptyList)
		// Each batch is small, so only the running total can trip the limit.
		for range maxPicklePoint/1000 + 2 {
			b.op(opMark)
			b.Write(bytes.Repeat([]byte{opEmptyTuple}, 1000))
			b.op(opAppends)
		}
		b.op(opStop)
		_, err := DecodePickle(b.Bytes())
		require.ErrorContains(t, err, "list items")
	})

	t.Run("many points are accepted", func(t *testing.T) {
		b := &pickleBuilder{}
		b.op(opProto, 2, opEmptyList, opMark)
		const n = 5000
		for i := range n {
			b.point(opShortBinUni, "m", int32(i), float64(i))
		}
		b.op(opAppends, opStop)
		points, err := DecodePickle(b.Bytes())
		require.NoError(t, err)
		require.Len(t, points, n)
		require.Equal(t, float64(n-1), points[n-1].Value)
	})
}

// A cut at any offset must give an error, never a panic or a partial result.
func TestDecodePickleTruncation(t *testing.T) {
	for name, fixture := range map[string]string{"proto 2": goldenProto2, "proto 4": goldenProto4} {
		full := mustHex(t, fixture)
		for n := range len(full) {
			points, err := DecodePickle(full[:n])
			require.Error(t, err, "%s cut to %d bytes", name, n)
			require.Nil(t, points)
		}
	}
}

// Flipping every byte of a valid pickle must never panic, and anything that
// still decodes must come back as well formed points.
func TestDecodePickleCorruption(t *testing.T) {
	full := mustHex(t, goldenProto2)
	for i := range full {
		for _, v := range []byte{0x00, 0x01, 0x7f, 0x80, 0xff} {
			data := bytes.Clone(full)
			data[i] = v
			points, err := DecodePickle(data)
			if err != nil {
				require.Nil(t, points)
				continue
			}
			for _, p := range points {
				require.False(t, math.IsNaN(p.Timestamp) || math.IsInf(p.Timestamp, 0))
			}
		}
	}
}

func FuzzDecodePickle(f *testing.F) {
	for _, fixture := range []string{goldenProto2, goldenProto3, goldenProto4, goldenProto5, goldenEmpty, goldenInts} {
		b, err := hex.DecodeString(fixture)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(goldenProto0))
	f.Add(mustHex(f, goldenProto1))
	f.Add([]byte("(l(S'a'\n(L1700000000L\nS'4.5'\ntta."))
	f.Add([]byte("cos\nsystem\n(S'id'\ntR."))
	f.Add([]byte{opProto, 2, opFrame, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		points, err := DecodePickle(data)
		if err != nil {
			if points != nil {
				t.Fatalf("got points %v together with error %v", points, err)
			}
			return
		}
		for _, p := range points {
			if math.IsNaN(p.Timestamp) || math.Abs(p.Timestamp) > maxPickleTimestamp {
				t.Fatalf("accepted timestamp %v", p.Timestamp)
			}
		}
	})
}

func frameOf(payload []byte) []byte {
	out := make([]byte, 4, 4+len(payload))
	binary.BigEndian.PutUint32(out, uint32(len(payload)))
	return append(out, payload...)
}

func TestReadPickleFrame(t *testing.T) {
	payload := mustHex(t, goldenProto2)

	t.Run("two frames then EOF", func(t *testing.T) {
		r := bytes.NewReader(append(frameOf(payload), frameOf([]byte{1, 2, 3})...))
		got, err := ReadPickleFrame(r, MaxPickleFrameSize)
		require.NoError(t, err)
		require.Equal(t, payload, got)
		got, err = ReadPickleFrame(r, MaxPickleFrameSize)
		require.NoError(t, err)
		require.Equal(t, []byte{1, 2, 3}, got)
		_, err = ReadPickleFrame(r, MaxPickleFrameSize)
		require.Equal(t, io.EOF, err)
	})

	t.Run("frame exactly at the limit", func(t *testing.T) {
		got, err := ReadPickleFrame(bytes.NewReader(frameOf(make([]byte, 64))), 64)
		require.NoError(t, err)
		require.Len(t, got, 64)
	})

	t.Run("frame over the limit", func(t *testing.T) {
		_, err := ReadPickleFrame(bytes.NewReader(frameOf(make([]byte, 65))), 64)
		require.ErrorIs(t, err, ErrPickleFrameTooLarge)
	})

	t.Run("header claims four gigabytes without data", func(t *testing.T) {
		_, err := ReadPickleFrame(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff}), MaxPickleFrameSize)
		require.ErrorIs(t, err, ErrPickleFrameTooLarge)
	})

	t.Run("zero length frame", func(t *testing.T) {
		_, err := ReadPickleFrame(bytes.NewReader([]byte{0, 0, 0, 0}), MaxPickleFrameSize)
		require.ErrorIs(t, err, ErrPickleEmptyFrame)
	})

	t.Run("truncated header", func(t *testing.T) {
		_, err := ReadPickleFrame(bytes.NewReader([]byte{0, 0}), MaxPickleFrameSize)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})

	t.Run("truncated body", func(t *testing.T) {
		data := frameOf(payload)
		_, err := ReadPickleFrame(bytes.NewReader(data[:len(data)-3]), MaxPickleFrameSize)
		require.True(t, errors.Is(err, io.ErrUnexpectedEOF), "got %v", err)
	})
}
