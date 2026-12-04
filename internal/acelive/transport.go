package acelive

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// A transport file is the magic followed by a bencoded dictionary, AES-128-CBC with a fixed key and iv.
var (
	transportMagic = []byte("AceStreamTransport\x00\x02")
	transportKey   = mustHex("a50c4e33a2f48cc50ce275c9ff3a31bf")
	transportIV    = mustHex("74e9cdd6391bcbd565f99503313329a3")
)

// infohashKeys are hashed in this order, those present only; provider_sid is one, unlike in aceclient.
var infohashKeys = []string{"name", "authmethod", "pubkey", "piece_length", "chunk_length", "bitrate",
	"premium", "commerce", "provider_key", "provider_sid", "sharing", "private", "license"}

var errTransport = errors.New("not a transport file")

// readTransport answers the hex infohash, sha1 of bencode([[key, value], ...]), and the trackers.
func readTransport(raw []byte) (swarm, error) {
	dict, err := decryptTransport(raw)
	if err != nil {
		return swarm{}, err
	}
	var pairs []any
	for _, k := range infohashKeys {
		if v, ok := dict[k]; ok {
			pairs = append(pairs, []any{k, v})
		}
	}
	var buf bytes.Buffer
	bencode(&buf, pairs)
	sum := sha1.Sum(buf.Bytes())
	return swarm{Infohash: hex.EncodeToString(sum[:]), Trackers: trackers(dict["trackers"])}, nil
}

// trackers flattens the announce list: entries may be lists, or several URLs apart by spaces.
func trackers(v any) []string {
	var out []string
	seen := map[string]bool{}
	var add func(any)
	add = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				add(x)
			}
		case string:
			for _, u := range strings.Fields(v) {
				if !seen[u] {
					seen[u] = true
					out = append(out, u)
				}
			}
		}
	}
	add(v)
	return out
}

func decryptTransport(raw []byte) (map[string]any, error) {
	body, ok := bytes.CutPrefix(raw, transportMagic)
	if !ok || len(body) == 0 || len(body)%aes.BlockSize != 0 {
		return nil, errTransport
	}
	block, _ := aes.NewCipher(transportKey)
	plain := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, transportIV).CryptBlocks(plain, body)
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize {
		return nil, fmt.Errorf("%w: bad padding", errTransport)
	}
	v, err := bdecode(plain[:len(plain)-pad])
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errTransport, err)
	}
	dict, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: %T, not a dictionary", errTransport, v)
	}
	return dict, nil
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}
