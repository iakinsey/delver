package trap

import "fmt"

// BandPrefixes is the shared structural lookup encoding. Physical placement
// must not change band order, lexical candidate order, or the caller's global
// candidate bound.
func BandPrefixes(namespace string, signature []uint64) [][]byte {
	if len(signature) != 64 {
		return nil
	}
	keys := make([][]byte, 16)
	for band := range keys {
		keys[band] = []byte(fmt.Sprintf("%s%02d/%016x%016x%016x%016x/", namespace, band, signature[band*4], signature[band*4+1], signature[band*4+2], signature[band*4+3]))
	}
	return keys
}
