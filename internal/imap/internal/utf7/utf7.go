// Package utf7 implements the modified UTF-7 encoding of mailbox names that
// RFC 3501 section 5.1.3 defines.
package utf7

import (
	"encoding/base64"
)

const (
	minDirect = 0x20 // Minimum self-representing UTF-7 value
	maxDirect = 0x7E // Maximum self-representing UTF-7 value
)

var b64Enc = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,")
