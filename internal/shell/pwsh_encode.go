package shell

import (
	"encoding/base64"
	"encoding/binary"
	"unicode/utf16"
)

func encodePwshCommand(cmd string) string {
	units := utf16.Encode([]rune(cmd))
	buf := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[i*2:], u)
	}
	return base64.StdEncoding.EncodeToString(buf)
}
