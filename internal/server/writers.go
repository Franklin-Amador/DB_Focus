package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"

	"dbf/internal/catalog"
)

func writeRowDescriptionSelectOne(rw *bufio.ReadWriter) error {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, int16(1))
	buf.WriteString("?column?")
	buf.WriteByte(0)
	_ = binary.Write(&buf, binary.BigEndian, int32(0))
	_ = binary.Write(&buf, binary.BigEndian, int16(0))
	_ = binary.Write(&buf, binary.BigEndian, int32(23))
	_ = binary.Write(&buf, binary.BigEndian, int16(4))
	_ = binary.Write(&buf, binary.BigEndian, int32(-1))
	_ = binary.Write(&buf, binary.BigEndian, int16(0))
	return writeMessage(rw, 'T', buf.Bytes())
}

func writeSystemResult(rw *bufio.ReadWriter, result *catalog.SystemResult) {
	if len(result.Columns) > 0 {
		var sample []interface{}
		if len(result.Rows) > 0 {
			sample = result.Rows[0]
		}
		writeRowDescriptionForResult(rw, result.Columns, sample)
		for _, row := range result.Rows {
			writeDataRow(rw, row)
		}
	} else {
		writeEmptyRowDescription(rw)
	}
	writeCommandComplete(rw, result.Tag)
}

func writeDataRowSelectOne(rw *bufio.ReadWriter) error {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, int16(1))
	_ = binary.Write(&buf, binary.BigEndian, int32(1))
	buf.WriteString("1")
	return writeMessage(rw, 'D', buf.Bytes())
}

func writeEmptyRowDescription(rw *bufio.ReadWriter) error {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, int16(0))
	return writeMessage(rw, 'T', buf.Bytes())
}

func writeRowDescriptionForResult(rw *bufio.ReadWriter, columns []string, sampleRow []interface{}) error {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, int16(len(columns)))
	for i, col := range columns {
		var oid int32 = 25
		if sampleRow != nil && i < len(sampleRow) {
			oid = oidForValue(sampleRow[i])
		}
		buf.WriteString(col)
		buf.WriteByte(0)
		_ = binary.Write(&buf, binary.BigEndian, int32(0))
		_ = binary.Write(&buf, binary.BigEndian, int16(0))
		_ = binary.Write(&buf, binary.BigEndian, oid)
		_ = binary.Write(&buf, binary.BigEndian, int16(4))
		_ = binary.Write(&buf, binary.BigEndian, int32(-1))
		_ = binary.Write(&buf, binary.BigEndian, int16(0))
	}
	return writeMessage(rw, 'T', buf.Bytes())
}

func writeDataRow(rw *bufio.ReadWriter, values []interface{}) error {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, int16(len(values)))
	for _, val := range values {
		if val == nil {
			_ = binary.Write(&buf, binary.BigEndian, int32(-1)) // NULL
			continue
		}
		str := formatValue(val)
		if err := checkFieldSize(buf.Len(), len(str)); err != nil {
			return err
		}
		_ = binary.Write(&buf, binary.BigEndian, int32(len(str)))
		buf.WriteString(str)
	}
	return writeMessage(rw, 'D', buf.Bytes())
}

// checkFieldSize rejects a field whose length, or the message it would give,
// does not fit in the protocol's int32 lengths.
func checkFieldSize(used, n int) error {
	// 4 bytes for the field length and 4 for the message length.
	if int64(n) > math.MaxInt32-8-int64(used) {
		return fmt.Errorf("value of %d bytes is too large to send", n)
	}
	return nil
}

// formatValue renders a cell in the wire text format. Floats are written
// without exponent notation (1000000, not 1e+06).
func formatValue(val interface{}) string {
	switch v := val.(type) {
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	}
	return fmt.Sprintf("%v", val)
}

func oidForValue(val interface{}) int32 {
	switch v := val.(type) {
	case int:
		return oidForInt(int64(v))
	case int64:
		return oidForInt(v)
	case int32:
		return 23 // int4
	case bool:
		return 16 // bool
	case float32, float64:
		return 701 // float8
	default:
		return 25 // text
	}
}

// oidForInt announces int8 for values that do not fit in int4, so typed
// clients do not reject them.
func oidForInt(v int64) int32 {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 20 // int8
	}
	return 23 // int4
}
