// Oracle types, values and errors onto docklet-driver-api's shapes.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sijms/go-ora/v2/network"
)

const (
	oraInvalidCredentials = 1017
	oraUserCancel         = 1013
)

var (
	byteTokBuf [256][4]byte
	byteTokLen [256]uint8
)

func init() {
	for i := range 256 {
		s := "," + strconv.Itoa(i)
		copy(byteTokBuf[i][:], s)
		byteTokLen[i] = uint8(len(s))
	}
}

// byteArray marshals as JSON [0..255] with zero []int allocation or reflection.
type byteArray []byte

func (b byteArray) MarshalJSON() ([]byte, error) {
	return appendBytes(make([]byte, 0, len(b)*4+4), b), nil
}

func appendBytes(dst, b []byte) []byte {
	if len(b) == 0 {
		return append(dst, '[', ']')
	}
	need := len(b)*4 + 4
	if cap(dst)-len(dst) < need {
		grown := make([]byte, len(dst), max(cap(dst)*2, len(dst)+need))
		copy(grown, dst)
		dst = grown
	}
	pos := len(dst)
	buf := dst[:pos+need]
	buf[pos] = '['
	pos++
	first := byteTokBuf[b[0]]
	firstLen := int(byteTokLen[b[0]]) - 1
	buf[pos], buf[pos+1], buf[pos+2] = first[1], first[2], first[3]
	pos += firstLen
	for _, v := range b[1:] {
		tok := byteTokBuf[v]
		buf[pos], buf[pos+1], buf[pos+2], buf[pos+3] = tok[0], tok[1], tok[2], tok[3]
		pos += int(byteTokLen[v])
	}
	buf[pos] = ']'
	return buf[:pos+1]
}

// appendJSONString writes an RFC 8259 JSON string without HTML escaping (<, >, &).
func appendJSONString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			if r == '\u2028' {
				dst = append(dst, `\u2028`...)
			} else if r == '\u2029' {
				dst = append(dst, `\u2029`...)
			} else {
				dst = append(dst, `\ufffd`...)
			}
			i += size
			start = i
		} else {
			i += size
		}
	}
	return append(append(dst, s[start:]...), '"')
}

func nonFiniteText(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	return "-Infinity"
}

func (v Value) appendJSON(dst []byte) []byte {
	switch v.Type {
	case "null":
		return append(dst, `{"type":"null"}`...)
	case "bool":
		if b, _ := v.Value.(bool); b {
			return append(dst, `{"type":"bool","value":true}`...)
		}
		return append(dst, `{"type":"bool","value":false}`...)
	case "int":
		n, ok := v.Value.(int64)
		if !ok {
			if i, ok2 := v.Value.(int); ok2 {
				n = int64(i)
			}
		}
		return append(strconv.AppendInt(append(dst, `{"type":"int","value":`...), n, 10), '}')
	case "float":
		f, _ := v.Value.(float64)
		if f32, ok := v.Value.(float32); ok {
			f = float64(f32)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return append(appendJSONString(append(dst, `{"type":"text","value":`...), nonFiniteText(f)), '}')
		}
		return append(strconv.AppendFloat(append(dst, `{"type":"float","value":`...), f, 'g', -1, 64), '}')
	case "text":
		s, _ := v.Value.(string)
		return append(appendJSONString(append(dst, `{"type":"text","value":`...), s), '}')
	case "bytes":
		dst = append(dst, `{"type":"bytes","value":`...)
		switch b := v.Value.(type) {
		case byteArray:
			dst = appendBytes(dst, b)
		case []byte:
			dst = appendBytes(dst, b)
		case []int:
			dst = append(dst, '[')
			for i, n := range b {
				if i > 0 {
					dst = append(dst, ',')
				}
				dst = strconv.AppendInt(dst, int64(n), 10)
			}
			dst = append(dst, ']')
		default:
			dst = append(dst, "[]"...)
		}
		return append(dst, '}')
	}
	return append(appendJSONString(append(dst, `{"type":`...), v.Type), '}')
}

func (v Value) MarshalJSON() ([]byte, error) { return v.appendJSON(make([]byte, 0, 32)), nil }

func (r QueryResult) appendJSON(dst []byte) []byte {
	dst = appendJSONString(append(dst, `{"queryId":`...), r.QueryID)
	dst = append(dst, `,"columns":[`...)
	for i, c := range r.Columns {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(append(dst, `{"name":`...), c.Name)
		dst = append(appendJSONString(append(dst, `,"dataType":`...), c.DataType), '}')
	}
	dst = append(dst, `],"rows":[`...)
	for i, row := range r.Rows {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, '[')
		for j, cell := range row {
			if j > 0 {
				dst = append(dst, ',')
			}
			dst = cell.appendJSON(dst)
		}
		dst = append(dst, ']')
	}
	dst = append(dst, `],"rowsAffected":`...)
	if r.RowsAffected == nil {
		dst = append(dst, "null"...)
	} else {
		dst = strconv.AppendInt(dst, *r.RowsAffected, 10)
	}
	dst = strconv.AppendBool(append(dst, `,"truncated":`...), r.Truncated)
	dst = strconv.AppendInt(append(dst, `,"elapsedMs":`...), r.ElapsedMs, 10)
	dst = strconv.AppendBool(append(dst, `,"inTransaction":`...), r.InTransaction)
	return append(dst, '}')
}

// MarshalJSON encodes QueryResult in one pass without per-cell reflection.
func (r QueryResult) MarshalJSON() ([]byte, error) {
	est := 128 + len(r.Columns)*48
	if len(r.Rows) > 0 {
		est += len(r.Rows) * max(1, len(r.Rows[0])) * 24
	}
	return r.appendJSON(make([]byte, 0, est)), nil
}

func oraCode(err error) int {
	var oracle *network.OracleError
	if errors.As(err, &oracle) {
		return oracle.ErrCode
	}
	return 0
}

// redactSecrets strips user:pass@ credentials from oracle:// URLs before returning errors.
func redactSecrets(msg string) string {
	var b strings.Builder
	for {
		i := strings.Index(msg, "://")
		if i < 0 {
			b.WriteString(msg)
			return b.String()
		}
		b.WriteString(msg[:i+3])
		rest := msg[i+3:]
		if at := strings.IndexByte(rest, '@'); at >= 0 && !strings.ContainsAny(rest[:at], " \t\r\n") {
			b.WriteString("***@")
			msg = rest[at+1:]
		} else {
			msg = rest
		}
	}
}

func connectError(err error) *DatabaseError {
	if oraCode(err) == oraInvalidCredentials {
		return &DatabaseError{Code: "authenticationFailed"}
	}
	return &DatabaseError{Code: "connectionFailed", Message: redactSecrets(err.Error())}
}

func queryError(err error, queryID string) *DatabaseError {
	code := oraCode(err)
	if queryID != "" && (code == oraUserCancel || errors.Is(err, context.Canceled)) {
		return &DatabaseError{Code: "cancelled", Query: queryID}
	}
	e := &DatabaseError{Code: "query", Message: redactSecrets(strings.TrimSpace(err.Error()))}
	if code != 0 {
		state := fmt.Sprintf("ORA-%05d", code)
		e.SQLState = &state
	}
	return e
}

func columnType(dataType string, charLength, precision, scale sql.NullInt64) string {
	switch dataType {
	case "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR", "RAW", "VARCHAR":
		if charLength.Valid && charLength.Int64 > 0 {
			return fmt.Sprintf("%s(%d)", dataType, charLength.Int64)
		}
	case "NUMBER":
		if precision.Valid && scale.Valid && scale.Int64 != 0 {
			return fmt.Sprintf("NUMBER(%d,%d)", precision.Int64, scale.Int64)
		}
		if precision.Valid {
			return fmt.Sprintf("NUMBER(%d)", precision.Int64)
		}
		if scale.Valid && scale.Int64 == 0 {
			return "INTEGER"
		}
	}
	return dataType
}

var wireTypeNames = map[string]string{
	"OCIClobLocator": "CLOB", "OCIBlobLocator": "BLOB", "OCIFileLocator": "BFILE",
	"LongRaw": "LONG RAW", "LongVarChar": "LONG", "IBFloat": "BINARY_FLOAT", "IBDouble": "BINARY_DOUBLE",
	"TimeStampDTY": "TIMESTAMP", "TIMESTAMP": "TIMESTAMP",
	"TimeStampTZ_DTY": "TIMESTAMP WITH TIME ZONE", "TimeStampTZ": "TIMESTAMP WITH TIME ZONE",
	"TimeStampLTZ_DTY": "TIMESTAMP WITH LOCAL TIME ZONE", "TimeStampeLTZ": "TIMESTAMP WITH LOCAL TIME ZONE",
	"IntervalYM_DTY": "INTERVAL YEAR TO MONTH", "IntervalDS_DTY": "INTERVAL DAY TO SECOND",
	"XMLType": "XMLTYPE", "OCIXMLType": "XMLTYPE", "Boolean": "BOOLEAN",
}

func formatWireNumber(precision, scale int64) string {
	if scale == 255 || scale == 129 || scale == -127 {
		return "NUMBER"
	}
	if scale > 127 && scale < 255 {
		scale = int64(int8(scale))
	}
	if precision > 0 && scale != 0 {
		return fmt.Sprintf("NUMBER(%d,%d)", precision, scale)
	}
	if precision > 0 {
		return fmt.Sprintf("NUMBER(%d)", precision)
	}
	return "NUMBER"
}

func resultType(column *sql.ColumnType) string {
	name := column.DatabaseTypeName()
	switch name {
	case "NUMBER":
		p, s, _ := column.DecimalSize()
		return formatWireNumber(p, s)
	case "NCHAR":
		if n, ok := column.Length(); ok && n > 0 {
			return fmt.Sprintf("VARCHAR2(%d)", n)
		}
		return "VARCHAR2"
	case "CHAR":
		if n, ok := column.Length(); ok && n > 0 {
			return fmt.Sprintf("CHAR(%d)", n)
		}
		return "CHAR"
	}
	if mapped, ok := wireTypeNames[name]; ok {
		return mapped
	}
	return name
}

type columnMeta struct {
	isNumber, isSmallInt bool
	timeFormat           string
}

func newColumnMeta(column *sql.ColumnType) columnMeta {
	dbType := column.DatabaseTypeName()
	m := columnMeta{isNumber: dbType == "NUMBER", timeFormat: "2006-01-02 15:04:05.999999999"}
	if m.isNumber {
		p, s, _ := column.DecimalSize()
		m.isSmallInt = p >= 1 && p <= 18 && s == 0
	} else if dbType == "DATE" {
		m.timeFormat = "2006-01-02 15:04:05"
	} else if strings.Contains(dbType, "TZ") {
		m.timeFormat = "2006-01-02 15:04:05.999999999 -07:00"
	}
	return m
}

func cellWithMeta(raw any, meta columnMeta) Value {
	if raw == nil {
		return Value{Type: "null"}
	}
	switch v := raw.(type) {
	case []byte:
		cp := make(byteArray, len(v))
		copy(cp, v)
		return Value{Type: "bytes", Value: cp}
	case bool:
		return Value{Type: "bool", Value: v}
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return Value{Type: "text", Value: nonFiniteText(f)}
		}
		return Value{Type: "float", Value: f}
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return Value{Type: "text", Value: nonFiniteText(v)}
		}
		if meta.isNumber {
			return Value{Type: "text", Value: strconv.FormatFloat(v, 'f', -1, 64)}
		}
		return Value{Type: "float", Value: v}
	case int64:
		return Value{Type: "int", Value: v}
	case time.Time:
		return Value{Type: "text", Value: v.Format(meta.timeFormat)}
	case string:
		if meta.isSmallInt {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return Value{Type: "int", Value: n}
			}
		}
		return Value{Type: "text", Value: v}
	}
	return Value{Type: "text", Value: fmt.Sprint(raw)}
}
