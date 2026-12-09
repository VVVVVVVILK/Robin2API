package wire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"unicode/utf8"
)

const (
	maxToolCalls    = 40
	maxToolDepth    = 20
	maxToolNodes    = 5000
	maxToolBytes    = 320 * 1024
	maxToolFrameLen = 1024 * 1024
)

// NativeToolCall 表示解码后的原生客户端函数调用事件。
type NativeToolCall struct {
	Name          string
	FunctionID    string
	ArgumentsJSON string
}

// NativeToolOperation 表示原生工具流中的单次操作事件。
type NativeToolOperation struct {
	Ended       bool
	OperationID []byte
	Calls       []NativeToolCall
}

// DecodeNativeToolOperation 解析原生客户端工具操作帧（调用请求或结束标记）。
func DecodeNativeToolOperation(data []byte) (*NativeToolOperation, error) {
	if len(data) > maxToolFrameLen {
		return nil, errors.New("wire: native tool operation exceeds budget")
	}
	fields, err := Parse(data)
	if err != nil {
		return nil, err
	}
	reqField, err := FindOne(fields, 1, WireBytes)
	if err != nil {
		return nil, err
	}
	endField, err := FindOne(fields, 2, WireBytes)
	if err != nil {
		return nil, err
	}
	if reqField != nil && endField != nil {
		return nil, errors.New("wire: ambiguous tool operation frame")
	}
	if reqField == nil {
		if endField != nil && len(endField.Payload) == 0 {
			return &NativeToolOperation{Ended: true}, nil
		}
		return nil, errors.New("wire: invalid native tool end frame")
	}
	reqFields, err := Parse(reqField.Payload)
	if err != nil {
		return nil, err
	}
	idField, err := FindOne(reqFields, 1, WireBytes)
	if err != nil || idField == nil {
		return nil, errors.New("wire: missing operation id")
	}
	if len(FindAll(reqFields, 2)) > 0 {
		return nil, errors.New("wire: unsupported operation dependencies")
	}
	if skipField, err := FindOne(reqFields, 4, WireVarint); err == nil && skipField != nil {
		if v, err := ScalarUint64(skipField); err != nil || v != 0 {
			return nil, errors.New("wire: unsupported skip_results")
		}
	}
	payloadWrap, err := FindOne(reqFields, 3, WireBytes)
	if err != nil || payloadWrap == nil {
		return nil, errors.New("wire: missing operation payload")
	}
	pwFields, err := Parse(payloadWrap.Payload)
	if err != nil {
		return nil, err
	}
	argsField, err := FindOne(pwFields, 1082, WireBytes)
	if err != nil || argsField == nil {
		return nil, errors.New("wire: missing client function call args")
	}
	calls, err := ParseToolArgs(argsField.Payload)
	if err != nil {
		return nil, err
	}
	return &NativeToolOperation{
		Ended:       false,
		OperationID: append([]byte(nil), idField.Payload...),
		Calls:       calls,
	}, nil
}

// ParseToolArgs 解析重复的客户端函数调用 protobuf 参数列表。
func ParseToolArgs(data []byte) ([]NativeToolCall, error) {
	if len(data) > maxToolFrameLen {
		return nil, errors.New("wire: function call args exceed budget")
	}
	callFields, err := Parse(data)
	if err != nil || len(callFields) == 0 || len(callFields) > maxToolCalls {
		return nil, errors.New("wire: invalid function call list")
	}
	seenIDs := make(map[string]struct{}, len(callFields))
	out := make([]NativeToolCall, 0, len(callFields))
	for _, cf := range callFields {
		if cf.Number != 1 || cf.Wire != WireBytes {
			return nil, errors.New("wire: unexpected field in function call list")
		}
		itemFields, err := Parse(cf.Payload)
		if err != nil {
			return nil, err
		}
		nameF, err := FindOne(itemFields, 1, WireBytes)
		if err != nil || nameF == nil || !utf8.Valid(nameF.Payload) || len(nameF.Payload) == 0 || len(nameF.Payload) > 64 {
			return nil, errors.New("wire: invalid function name")
		}
		idF, err := FindOne(itemFields, 2, WireBytes)
		if err != nil || idF == nil || !utf8.Valid(idF.Payload) || len(idF.Payload) == 0 || len(idF.Payload) > 4096 {
			return nil, errors.New("wire: invalid function id")
		}
		fnID := string(idF.Payload)
		if _, dup := seenIDs[fnID]; dup {
			return nil, errors.New("wire: duplicate function id")
		}
		seenIDs[fnID] = struct{}{}
		argsF, err := FindOne(itemFields, 3, WireBytes)
		if err != nil {
			return nil, err
		}
		var argsBytes []byte
		if argsF != nil {
			argsBytes = argsF.Payload
		}
		nodes := 0
		valMap, err := decodeStruct(argsBytes, &nodes, 0)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(valMap)
		if err != nil || len(encoded) > maxToolBytes {
			return nil, errors.New("wire: serialized arguments exceed budget")
		}
		out = append(out, NativeToolCall{
			Name:          string(nameF.Payload),
			FunctionID:    fnID,
			ArgumentsJSON: string(encoded),
		})
	}
	return out, nil
}

func decodeStruct(data []byte, nodes *int, depth int) (map[string]any, error) {
	*nodes++
	if *nodes > maxToolNodes || depth > maxToolDepth {
		return nil, errors.New("wire: struct exceeds depth/node budget")
	}
	fields, err := Parse(data)
	if err != nil {
		return nil, err
	}
	res := make(map[string]any, len(fields))
	for _, f := range fields {
		if f.Number != 1 || f.Wire != WireBytes {
			return nil, errors.New("wire: invalid struct entry")
		}
		ef, err := Parse(f.Payload)
		if err != nil {
			return nil, err
		}
		kField, err := FindOne(ef, 1, WireBytes)
		if err != nil || kField == nil || !utf8.Valid(kField.Payload) || len(kField.Payload) > 256 {
			return nil, errors.New("wire: invalid struct key")
		}
		vField, err := FindOne(ef, 2, WireBytes)
		if err != nil || vField == nil {
			return nil, errors.New("wire: missing struct value")
		}
		key := string(kField.Payload)
		if _, exists := res[key]; exists {
			return nil, errors.New("wire: duplicate struct key")
		}
		val, err := decodeValue(vField.Payload, nodes, depth+1)
		if err != nil {
			return nil, err
		}
		res[key] = val
	}
	return res, nil
}

func decodeValue(data []byte, nodes *int, depth int) (any, error) {
	*nodes++
	if *nodes > maxToolNodes || depth > maxToolDepth {
		return nil, errors.New("wire: value exceeds depth/node budget")
	}
	fields, err := Parse(data)
	if err != nil || len(fields) != 1 {
		return nil, errors.New("wire: malformed google.protobuf.Value")
	}
	f := fields[0]
	switch {
	case f.Number == 1 && f.Wire == WireVarint:
		v, err := ScalarUint64(&f)
		if err != nil || v != 0 {
			return nil, errors.New("wire: invalid null value")
		}
		return nil, nil
	case f.Number == 2 && f.Wire == WireFixed64:
		n, err := Float64Value(&f)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, errors.New("wire: invalid number value")
		}
		return n, nil
	case f.Number == 3 && f.Wire == WireBytes:
		if !utf8.Valid(f.Payload) {
			return nil, errors.New("wire: invalid UTF-8 string value")
		}
		return string(f.Payload), nil
	case f.Number == 4 && f.Wire == WireVarint:
		v, err := ScalarUint64(&f)
		if err != nil || v > 1 {
			return nil, errors.New("wire: invalid bool value")
		}
		return v == 1, nil
	case f.Number == 5 && f.Wire == WireBytes:
		return decodeStruct(f.Payload, nodes, depth+1)
	case f.Number == 6 && f.Wire == WireBytes:
		lf, err := Parse(f.Payload)
		if err != nil {
			return nil, err
		}
		arr := make([]any, 0, len(lf))
		for _, item := range lf {
			if item.Number != 1 || item.Wire != WireBytes {
				return nil, errors.New("wire: invalid list value item")
			}
			v, err := decodeValue(item.Payload, nodes, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("wire: unsupported value field %d", f.Number)
	}
}

// EncodeNativeToolResults 编码多轮原生工具执行结果帧。
func EncodeNativeToolResults(op *NativeToolOperation, outputs []string, turnSequence uint64) ([]byte, error) {
	if op == nil || op.Ended || len(op.OperationID) == 0 {
		return nil, errors.New("wire: invalid tool operation")
	}
	if len(op.Calls) == 0 || len(op.Calls) != len(outputs) || len(op.Calls) > maxToolCalls {
		return nil, errors.New("wire: mismatched tool outputs count")
	}
	if turnSequence == 0 || turnSequence > 0x7fffffff {
		return nil, errors.New("wire: invalid turn sequence")
	}
	var respParts [][]byte
	seen := make(map[string]struct{}, len(op.Calls))
	for i, c := range op.Calls {
		if c.Name == "" || c.FunctionID == "" || !utf8.ValidString(outputs[i]) || len(outputs[i]) > maxToolBytes {
			return nil, errors.New("wire: invalid tool output entry")
		}
		if _, dup := seen[c.FunctionID]; dup {
			return nil, errors.New("wire: duplicate function id in outputs")
		}
		seen[c.FunctionID] = struct{}{}
		entry := Concat(
			FieldString(1, c.Name),
			FieldString(2, c.FunctionID),
			FieldBytes(3, FieldBytes(1, Concat(
				FieldString(1, "output"),
				FieldBytes(2, FieldString(3, outputs[i])),
			))),
		)
		respParts = append(respParts, FieldBytes(1, entry))
	}
	result := Concat(
		FieldBytes(1, op.OperationID),
		FieldBytes(2, FieldBytes(1, FieldBytes(1002, Concat(respParts...)))),
	)
	return Concat(FieldVarint(1, turnSequence), FieldBytes(1011, FieldBytes(1, result))), nil
}

// EncodeNativeToolResultsEnd 编码原生工具结果流的结束标记帧。
func EncodeNativeToolResultsEnd(turnSequence uint64) []byte {
	return Concat(FieldVarint(1, turnSequence), FieldBytes(1011, FieldBytes(2, nil)))
}

// EncodeJSONStruct 将 Go map[string]any 编码为 google.protobuf.Struct。
func EncodeJSONStruct(m map[string]any) ([]byte, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts [][]byte
	for _, k := range keys {
		vb, err := encodeJSONValue(m[k])
		if err != nil {
			return nil, err
		}
		parts = append(parts, FieldBytes(1, Concat(FieldString(1, k), FieldBytes(2, vb))))
	}
	return Concat(parts...), nil
}

func encodeJSONValue(v any) ([]byte, error) {
	switch val := v.(type) {
	case nil:
		return FieldVarint(1, 0), nil
	case float64:
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(val))
		tag := AppendVarint(nil, (2<<3)|uint64(WireFixed64))
		return append(tag, b[:]...), nil
	case int:
		return encodeJSONValue(float64(val))
	case string:
		return FieldString(3, val), nil
	case bool:
		b := uint64(0)
		if val {
			b = 1
		}
		return FieldVarint(4, b), nil
	case map[string]any:
		sb, err := EncodeJSONStruct(val)
		if err != nil {
			return nil, err
		}
		return FieldBytes(5, sb), nil
	case []any:
		var items [][]byte
		for _, item := range val {
			ib, err := encodeJSONValue(item)
			if err != nil {
				return nil, err
			}
			items = append(items, FieldBytes(1, ib))
		}
		return FieldBytes(6, Concat(items...)), nil
	default:
		return nil, fmt.Errorf("wire: unsupported JSON value type %T", v)
	}
}
