package convert

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

func protoBytes(field int, value []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(field<<3|2))
	out = binary.AppendUvarint(out, uint64(len(value)))
	return append(out, value...)
}

func protoText(field int, value string) []byte { return protoBytes(field, []byte(value)) }

func protoNumber(field int, value uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(field<<3)), value)
}

func protoJoin(fields ...[]byte) []byte { return bytes.Join(fields, nil) }

func protoValues(data []byte, field int) ([][]byte, error) {
	fields, err := protoFields(data)
	return fields[field], err
}

func protoFields(data []byte) (map[int][][]byte, error) {
	out := map[int][][]byte{}
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag>>3 == 0 {
			return nil, fmt.Errorf("invalid protobuf field")
		}
		data = data[n:]
		size := 0
		switch tag & 7 {
		case 0:
			_, size = binary.Uvarint(data)
		case 1:
			size = 8
		case 2:
			length, n := binary.Uvarint(data)
			if n <= 0 || length > uint64(len(data)-n) {
				return nil, fmt.Errorf("invalid protobuf length")
			}
			data, size = data[n:], int(length)
		case 5:
			size = 4
		default:
			return nil, fmt.Errorf("unsupported protobuf wire type %d", tag&7)
		}
		if size < 0 || size > len(data) || size == 0 && tag&7 != 2 {
			return nil, fmt.Errorf("truncated protobuf field")
		}
		out[int(tag>>3)] = append(out[int(tag>>3)], data[:size])
		data = data[size:]
	}
	return out, nil
}

func protoAt(data []byte, path ...int) ([]byte, error) {
	for i, field := range path {
		values, err := protoValues(data, field)
		if err != nil || len(values) == 0 {
			return nil, err
		}
		if i < len(path)-1 && len(values) > 1 {
			data = bytes.Join(values, nil)
		} else {
			data = values[len(values)-1]
		}
	}
	return data, nil
}
