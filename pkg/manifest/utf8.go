package manifest

import "unicode/utf8"

func utf8ValidString(s string) bool { return utf8.ValidString(s) }
func utf8ValidBytes(b []byte) bool  { return utf8.Valid(b) }
