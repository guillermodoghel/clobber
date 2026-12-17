package cardanosign

import (
	"errors"
	"fmt"
	"strings"
)

// bech32 (BIP-173, checksum constant 1) as Cardano uses it per CIP-5.
//
// One deliberate difference from BIP-173: no 90 character total length cap.
// CIP-5 relaxes it because Cardano base addresses are 108 characters, and a
// decoder that enforced the cap would reject valid addresses. Everything else
// (charset, HRP rules, the polymod) is BIP-173 verbatim, which is why the
// BIP-173 vectors in bech32_test.go pass unchanged.

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

var errBech32 = errors.New("cardanosign: invalid bech32")

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>uint(i))&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

func bech32HRPExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

func bech32Checksum(hrp string, data []byte) []byte {
	values := append(bech32HRPExpand(hrp), data...)
	values = append(values, 0, 0, 0, 0, 0, 0)
	polymod := bech32Polymod(values) ^ 1
	out := make([]byte, 6)
	for i := 0; i < 6; i++ {
		out[i] = byte((polymod >> uint(5*(5-i))) & 31)
	}
	return out
}

// convertBits regroups a byte slice from `from` bits per element to `to` bits
// per element. Padding is only ever legal when going from 8 to 5.
func convertBits(data []byte, from, to uint, pad bool) ([]byte, error) {
	var acc uint32
	var bits uint
	maxv := uint32(1<<to) - 1
	out := make([]byte, 0, len(data)*int(from)/int(to)+1)
	for _, b := range data {
		if uint32(b)>>from != 0 {
			return nil, fmt.Errorf("%w: value %d out of range for %d bits", errBech32, b, from)
		}
		acc = acc<<from | uint32(b)
		bits += from
		for bits >= to {
			bits -= to
			out = append(out, byte(acc>>bits&maxv))
		}
	}
	if pad {
		if bits > 0 {
			out = append(out, byte(acc<<(to-bits)&maxv))
		}
	} else if bits >= from || acc<<(to-bits)&maxv != 0 {
		return nil, fmt.Errorf("%w: illegal padding", errBech32)
	}
	return out, nil
}

// bech32EncodeRaw encodes already 5-bit-grouped data under hrp.
func bech32EncodeRaw(hrp string, data []byte) (string, error) {
	if len(hrp) == 0 {
		return "", fmt.Errorf("%w: empty hrp", errBech32)
	}
	lower := strings.ToLower(hrp)
	upper := strings.ToUpper(hrp)
	if hrp != lower && hrp != upper {
		return "", fmt.Errorf("%w: mixed case hrp %q", errBech32, hrp)
	}
	for i := 0; i < len(hrp); i++ {
		if hrp[i] < 33 || hrp[i] > 126 {
			return "", fmt.Errorf("%w: hrp character out of range", errBech32)
		}
	}
	for _, d := range data {
		if d > 31 {
			return "", fmt.Errorf("%w: data value %d is not 5 bits", errBech32, d)
		}
	}
	var sb strings.Builder
	sb.WriteString(lower)
	sb.WriteByte('1')
	for _, d := range append(append([]byte{}, data...), bech32Checksum(lower, data)...) {
		sb.WriteByte(bech32Charset[d])
	}
	if hrp == upper {
		return strings.ToUpper(sb.String()), nil
	}
	return sb.String(), nil
}

// bech32Encode encodes raw bytes: 8-bit to 5-bit regrouping, then bech32.
func bech32Encode(hrp string, payload []byte) (string, error) {
	data, err := convertBits(payload, 8, 5, true)
	if err != nil {
		return "", err
	}
	return bech32EncodeRaw(hrp, data)
}

// bech32DecodeRaw returns the hrp and the 5-bit data, checksum verified.
func bech32DecodeRaw(s string) (string, []byte, error) {
	if s != strings.ToLower(s) && s != strings.ToUpper(s) {
		return "", nil, fmt.Errorf("%w: mixed case", errBech32)
	}
	s = strings.ToLower(s)
	for i := 0; i < len(s); i++ {
		if s[i] < 33 || s[i] > 126 {
			return "", nil, fmt.Errorf("%w: character out of range", errBech32)
		}
	}
	pos := strings.LastIndexByte(s, '1')
	if pos < 1 || pos+7 > len(s) {
		return "", nil, fmt.Errorf("%w: bad separator position", errBech32)
	}
	hrp := s[:pos]
	data := make([]byte, 0, len(s)-pos-1)
	for i := pos + 1; i < len(s); i++ {
		idx := strings.IndexByte(bech32Charset, s[i])
		if idx < 0 {
			return "", nil, fmt.Errorf("%w: character %q not in charset", errBech32, s[i])
		}
		data = append(data, byte(idx))
	}
	if bech32Polymod(append(bech32HRPExpand(hrp), data...)) != 1 {
		return "", nil, fmt.Errorf("%w: checksum mismatch", errBech32)
	}
	return hrp, data[:len(data)-6], nil
}

// bech32Decode returns the hrp and the raw bytes behind a bech32 string.
func bech32Decode(s string) (string, []byte, error) {
	hrp, data, err := bech32DecodeRaw(s)
	if err != nil {
		return "", nil, err
	}
	payload, err := convertBits(data, 5, 8, false)
	if err != nil {
		return "", nil, err
	}
	return hrp, payload, nil
}
