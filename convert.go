// Oracle types, values and errors onto docklet-driver-api's shapes.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v2/network"
)

const (
	oraInvalidCredentials = 1017 // invalid username/password
	oraUserCancel         = 1013 // user requested cancel of current operation
)

func oraCode(err error) int {
	var oracle *network.OracleError
	if errors.As(err, &oracle) {
		return oracle.ErrCode
	}
	return 0
}

func connectError(err error) *DatabaseError {
	if oraCode(err) == oraInvalidCredentials {
		return &DatabaseError{Code: "authenticationFailed"}
	}
	return &DatabaseError{Code: "connectionFailed", Message: err.Error()}
}

// queryError: a cancel of query `queryID` (when given) is `cancelled`.
func queryError(err error, queryID string) *DatabaseError {
	code := oraCode(err)
	if queryID != "" && (code == oraUserCancel || errors.Is(err, context.Canceled)) {
		return &DatabaseError{Code: "cancelled", Query: queryID}
	}
	e := &DatabaseError{Code: "query", Message: strings.TrimSpace(err.Error())}
	if code != 0 {
		state := fmt.Sprintf("ORA-%05d", code)
		e.SQLState = &state
	}
	return e
}

// columnType formats an ALL_TAB_COLUMNS row's type like Oracle's DDL.
func columnType(dataType string, charLength, precision, scale sql.NullInt64) string {
	switch dataType {
	case "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR", "RAW", "VARCHAR":
		if charLength.Valid && charLength.Int64 > 0 {
			return fmt.Sprintf("%s(%d)", dataType, charLength.Int64)
		}
		return dataType
	case "NUMBER":
		switch {
		case precision.Valid && scale.Valid && scale.Int64 != 0:
			return fmt.Sprintf("NUMBER(%d,%d)", precision.Int64, scale.Int64)
		case precision.Valid:
			return fmt.Sprintf("NUMBER(%d)", precision.Int64)
		case scale.Valid && scale.Int64 == 0:
			return "INTEGER"
		}
		return "NUMBER"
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

// resultType names a result column's type as Oracle's DDL does.
func resultType(column *sql.ColumnType) string {
	name := column.DatabaseTypeName()
	switch name {
	case "NUMBER":
		precision, scale, _ := column.DecimalSize()
		// go-ora hands the scale over as Oracle's byte: 255 (or 129, -127)
		// when the column has none, as a plain NUMBER or a computed value.
		if scale == 255 || scale == 129 {
			return "NUMBER"
		}
		switch {
		case precision > 0 && scale != 0:
			return fmt.Sprintf("NUMBER(%d,%d)", precision, scale)
		case precision > 0:
			return fmt.Sprintf("NUMBER(%d)", precision)
		}
		return "NUMBER"
	case "NCHAR":
		// go-ora's NCHAR is the VARCHAR2 family's wire type.
		if length, ok := column.Length(); ok && length > 0 {
			return fmt.Sprintf("VARCHAR2(%d)", length)
		}
		return "VARCHAR2"
	case "CHAR":
		if length, ok := column.Length(); ok && length > 0 {
			return fmt.Sprintf("CHAR(%d)", length)
		}
		return "CHAR"
	}
	if mapped, ok := wireTypeNames[name]; ok {
		return mapped
	}
	return name
}

// columnMeta holds the per-column type properties computed once per query
// so the row loop avoids calling ColumnType methods on every cell.
type columnMeta struct {
	isNumber   bool
	isSmallInt bool
	timeFormat string
}

func newColumnMeta(column *sql.ColumnType) columnMeta {
	dbType := column.DatabaseTypeName()
	meta := columnMeta{
		isNumber:   dbType == "NUMBER",
		timeFormat: "2006-01-02 15:04:05.999999999",
	}
	if meta.isNumber {
		precision, scale, _ := column.DecimalSize()
		meta.isSmallInt = precision >= 1 && precision <= 18 && scale == 0
	} else if dbType == "DATE" {
		meta.timeFormat = "2006-01-02 15:04:05"
	} else if strings.Contains(dbType, "TZ") {
		meta.timeFormat = "2006-01-02 15:04:05.999999999 -07:00"
	}
	return meta
}

// cell converts one fetched value. Integer columns (NUMBER(1..18) with no
// scale) become `int`; other numbers, dates and text keep a text form so no
// precision is lost.
func cell(raw any, column *sql.ColumnType) Value {
	return cellWithMeta(raw, newColumnMeta(column))
}

func cellWithMeta(raw any, meta columnMeta) Value {
	if raw == nil {
		return Value{Type: "null"}
	}
	switch v := raw.(type) {
	case []byte:
		bytes := make([]int, len(v))
		for i, b := range v {
			bytes[i] = int(b)
		}
		return Value{Type: "bytes", Value: bytes}
	case bool:
		return Value{Type: "bool", Value: v}
	case float32:
		return Value{Type: "float", Value: float64(v)}
	case float64:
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

func formatTime(t time.Time, typeName string) string {
	switch {
	case typeName == "DATE":
		return t.Format("2006-01-02 15:04:05")
	case strings.Contains(typeName, "TZ"):
		return t.Format("2006-01-02 15:04:05.999999999 -07:00")
	}
	return t.Format("2006-01-02 15:04:05.999999999")
}
