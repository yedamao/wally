package feishu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Feishu long-connection WebSocket frames use the tiny pbbp2 protobuf
// schema (two messages: Frame and Header). Implementing its wire encoding
// directly avoids pulling in protobuf or the full Lark SDK.
const (
	frameMethodControl int32 = 0
	frameMethodData    int32 = 1

	headerType      = "type"
	headerMessageID = "message_id"
	headerSum       = "sum"
	headerSeq       = "seq"
	headerBizRT     = "biz_rt"

	msgTypePing  = "ping"
	msgTypePong  = "pong"
	msgTypeEvent = "event"
	msgTypeCard  = "card"
)

type frameHeader struct {
	Key   string
	Value string
}

type wsFrame struct {
	SeqID           uint64
	LogID           uint64
	Service         int32
	Method          int32
	Headers         []frameHeader
	PayloadEncoding string
	PayloadType     string
	Payload         []byte
	LogIDNew        string
}

func (f *wsFrame) header(key string) string {
	for _, h := range f.Headers {
		if h.Key == key {
			return h.Value
		}
	}
	return ""
}

func (f *wsFrame) setHeader(key, value string) {
	for i := range f.Headers {
		if f.Headers[i].Key == key {
			f.Headers[i].Value = value
			return
		}
	}
	f.Headers = append(f.Headers, frameHeader{Key: key, Value: value})
}

func appendTag(dst []byte, fieldNum uint64, wireType uint64) []byte {
	return binary.AppendUvarint(dst, (fieldNum<<3)|wireType)
}

func appendVarintField(dst []byte, fieldNum uint64, v uint64) []byte {
	if v == 0 {
		return dst
	}
	dst = appendTag(dst, fieldNum, 0)
	return binary.AppendUvarint(dst, v)
}

func appendBytesField(dst []byte, fieldNum uint64, b []byte) []byte {
	if len(b) == 0 {
		return dst
	}
	dst = appendTag(dst, fieldNum, 2)
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func appendStringField(dst []byte, fieldNum uint64, s string) []byte {
	if s == "" {
		return dst
	}
	return appendBytesField(dst, fieldNum, []byte(s))
}

func encodeHeader(h frameHeader) []byte {
	var b []byte
	b = appendStringField(b, 1, h.Key)
	b = appendStringField(b, 2, h.Value)
	return b
}

func encodeFrame(f wsFrame) []byte {
	var b []byte
	b = appendVarintField(b, 1, f.SeqID)
	b = appendVarintField(b, 2, f.LogID)
	b = appendVarintField(b, 3, uint64(f.Service))
	b = appendVarintField(b, 4, uint64(f.Method))
	for _, h := range f.Headers {
		hb := encodeHeader(h)
		b = appendTag(b, 5, 2)
		b = binary.AppendUvarint(b, uint64(len(hb)))
		b = append(b, hb...)
	}
	b = appendStringField(b, 6, f.PayloadEncoding)
	b = appendStringField(b, 7, f.PayloadType)
	b = appendBytesField(b, 8, f.Payload)
	b = appendStringField(b, 9, f.LogIDNew)
	return b
}

func decodeHeader(data []byte) (frameHeader, error) {
	var h frameHeader
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 {
			return h, errors.New("feishu: malformed header varint")
		}
		data = data[n:]
		fieldNum, wireType := tag>>3, tag&7
		val, rest, err := readWireField(data, wireType)
		if err != nil {
			return h, err
		}
		data = rest
		switch fieldNum {
		case 1:
			h.Key = string(val)
		case 2:
			h.Value = string(val)
		}
	}
	return h, nil
}

func decodeFrame(data []byte) (wsFrame, error) {
	var f wsFrame
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 {
			return f, errors.New("feishu: malformed frame tag")
		}
		data = data[n:]
		fieldNum, wireType := tag>>3, tag&7
		switch wireType {
		case 0:
			v, m := binary.Uvarint(data)
			if m <= 0 {
				return f, errors.New("feishu: malformed varint field")
			}
			data = data[m:]
			switch fieldNum {
			case 1:
				f.SeqID = v
			case 2:
				f.LogID = v
			case 3:
				f.Service = int32(v)
			case 4:
				f.Method = int32(v)
			}
		case 2:
			b, rest, err := readLengthDelimited(data)
			if err != nil {
				return f, err
			}
			data = rest
			switch fieldNum {
			case 5:
				h, err := decodeHeader(b)
				if err != nil {
					return f, err
				}
				f.Headers = append(f.Headers, h)
			case 6:
				f.PayloadEncoding = string(b)
			case 7:
				f.PayloadType = string(b)
			case 8:
				f.Payload = append([]byte(nil), b...)
			case 9:
				f.LogIDNew = string(b)
			}
		default:
			_, rest, err := readWireField(data, wireType)
			if err != nil {
				return f, err
			}
			data = rest
		}
	}
	return f, nil
}

func readLengthDelimited(data []byte) ([]byte, []byte, error) {
	l, n := binary.Uvarint(data)
	if n <= 0 {
		return nil, nil, errors.New("feishu: malformed length prefix")
	}
	data = data[n:]
	if uint64(len(data)) < l {
		return nil, nil, errors.New("feishu: truncated length-delimited field")
	}
	return data[:l], data[l:], nil
}

func readWireField(data []byte, wireType uint64) ([]byte, []byte, error) {
	switch wireType {
	case 0:
		_, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, nil, errors.New("feishu: malformed varint")
		}
		return nil, data[n:], nil
	case 1:
		if len(data) < 8 {
			return nil, nil, errors.New("feishu: truncated fixed64")
		}
		return nil, data[8:], nil
	case 2:
		return readLengthDelimited(data)
	case 5:
		if len(data) < 4 {
			return nil, nil, errors.New("feishu: truncated fixed32")
		}
		return nil, data[4:], nil
	default:
		return nil, nil, fmt.Errorf("feishu: unsupported wire type %d", wireType)
	}
}

// frameCombiner reassembles multi-part Feishu WebSocket payloads (sum > 1).
type frameCombiner struct {
	mu    sync.Mutex
	parts map[string]*partEntry
}

type partEntry struct {
	chunks  [][]byte
	got     int
	updated time.Time
}

func newFrameCombiner() *frameCombiner {
	return &frameCombiner{parts: map[string]*partEntry{}}
}

// add records one chunk and returns the complete payload once all sum
// chunks have arrived.
func (c *frameCombiner) add(msgID string, sum, seq int, payload []byte) ([]byte, bool) {
	if sum <= 1 {
		return payload, true
	}
	if seq < 0 || seq >= sum || sum > 64 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for k, e := range c.parts {
		if now.Sub(e.updated) > 30*time.Second {
			delete(c.parts, k)
		}
	}
	e := c.parts[msgID]
	if e == nil || len(e.chunks) != sum {
		e = &partEntry{chunks: make([][]byte, sum)}
		c.parts[msgID] = e
	}
	e.updated = now
	if e.chunks[seq] == nil {
		e.got++
	}
	e.chunks[seq] = append([]byte(nil), payload...)
	if e.got < sum {
		return nil, false
	}
	var full []byte
	for _, ch := range e.chunks {
		full = append(full, ch...)
	}
	delete(c.parts, msgID)
	return full, true
}
