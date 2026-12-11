package agents

// A reader for protobuf messages whose schema is not published: it walks the
// wire format and picks fields out by number.

// pbField is one field of a protobuf message.
type pbField struct {
	num   int
	varnt uint64 // the value of a varint field
	bytes []byte // the value of a length-delimited field
}

func pbVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * uint(i))
		if b[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}

// pbFields decodes the fields of a message. ok is false when b is not a
// well-formed message, which is how a string is told from a nested message.
func pbFields(b []byte) (fields []pbField, ok bool) {
	for len(b) > 0 {
		key, n := pbVarint(b)
		if n == 0 || key>>3 == 0 {
			return nil, false
		}
		b = b[n:]
		f := pbField{num: int(key >> 3)}
		switch key & 7 {
		case 0:
			v, n := pbVarint(b)
			if n == 0 {
				return nil, false
			}
			f.varnt, b = v, b[n:]
		case 1:
			if len(b) < 8 {
				return nil, false
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return nil, false
			}
			b = b[4:]
		case 2:
			size, n := pbVarint(b)
			if n == 0 || uint64(len(b)-n) < size {
				return nil, false
			}
			f.bytes, b = b[n:n+int(size)], b[n+int(size):]
		default:
			return nil, false
		}
		fields = append(fields, f)
	}
	return fields, true
}

// pbGet returns the first field at path, a list of field numbers from the
// outer message inward.
func pbGet(b []byte, path ...int) (pbField, bool) {
	for i, num := range path {
		fields, ok := pbFields(b)
		if !ok {
			return pbField{}, false
		}
		found := false
		for _, f := range fields {
			if f.num == num {
				if i == len(path)-1 {
					return f, true
				}
				b, found = f.bytes, true
				break
			}
		}
		if !found {
			return pbField{}, false
		}
	}
	return pbField{}, false
}

// pbString returns the text of the field at path, or "".
func pbString(b []byte, path ...int) string {
	f, _ := pbGet(b, path...)
	return string(f.bytes)
}
