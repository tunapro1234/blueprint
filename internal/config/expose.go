package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"

	"blueprint/internal/p2p"
	"blueprint/internal/safefile"
	"go.yaml.in/yaml/v3"
)

// RenameExposed carries a renamed agent over in the P2P expose lists: every
// p2p.peers.<peer>.expose entry naming old, alone or as tree:<old>, is
// changed to name. A <prefix>* entry is left as written. The file is
// edited in place, so everything else keeps its layout, and a result bp could
// not load back is never written. It returns the peers whose lists name old,
// changed unless dry. A YAML config is not edited; its peers are returned with
// an error saying to edit them by hand.
func RenameExposed(path, old, name string, dry bool) ([]string, error) {
	if path == "" || old == name {
		return nil, nil
	}
	data, snap, err := safefile.Read(path)
	if err != nil || !snap.Exists {
		return nil, err
	}
	if filepath.Ext(path) != ".json" {
		peers := yamlExposing(data, old)
		if len(peers) > 0 && !dry {
			return peers, fmt.Errorf("%s is not JSON; change %s to %s in p2p.peers.{%s}.expose by hand, then run bp p2p reload", path, old, name, joinNames(peers))
		}
		return peers, nil
	}
	spans, peers, err := exposeSpans(data, old)
	if err != nil {
		return nil, fmt.Errorf("read p2p expose lists in %s: %w", path, err)
	}
	if len(spans) == 0 || dry {
		return peers, nil
	}
	var out bytes.Buffer
	last := 0
	for _, span := range spans {
		replacement := name
		if span[2] == 1 {
			replacement = p2p.TreeExpose + name
		}
		quoted, _ := json.Marshal(replacement)
		out.Write(data[last:span[0]])
		out.Write(quoted)
		last = span[1]
	}
	out.Write(data[last:])
	updated := out.Bytes()
	if err := verifyExposed(updated, old, name, peers); err != nil {
		return nil, fmt.Errorf("update %s: %w; the file was not changed", path, err)
	}
	if err := safefile.Replace(snap, updated, snap.Mode(0o600)); err != nil {
		return nil, err
	}
	return peers, nil
}

// exposeSpans finds the byte ranges of the expose entries equal to old or to
// tree:old; the third value is 1 for a tree entry.
func exposeSpans(data []byte, old string) ([][3]int, []string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	var spans [][3]int
	var peers []string
	err := eachMember(decoder, func(key string) error {
		if key != "p2p" {
			return skipValue(decoder)
		}
		return eachMember(decoder, func(key string) error {
			if key != "peers" {
				return skipValue(decoder)
			}
			return eachMember(decoder, func(peerName string) error {
				return eachMember(decoder, func(key string) error {
					if key != "expose" {
						return skipValue(decoder)
					}
					return eachElement(decoder, func() error {
						token, err := decoder.Token()
						if err != nil {
							return err
						}
						if _, nested := token.(json.Delim); nested {
							return errors.New("an expose entry is not a string")
						}
						text, ok := token.(string)
						tree := 0
						switch {
						case ok && text == old:
						case ok && text == p2p.TreeExpose+old:
							tree = 1
						default:
							return nil
						}
						quoted, _ := json.Marshal(text)
						end := int(decoder.InputOffset())
						start := end - len(quoted)
						if start < 0 || !bytes.Equal(data[start:end], quoted) {
							return fmt.Errorf("the expose entry %s of peer %s is written with escapes; edit it by hand", old, peerName)
						}
						spans = append(spans, [3]int{start, end, tree})
						if !slices.Contains(peers, peerName) {
							peers = append(peers, peerName)
						}
						return nil
					})
				})
			})
		})
	})
	return spans, peers, err
}

// eachMember calls fn for every key of the object that is the decoder's next
// value; fn must consume the member's value. A value that is not an object
// is skipped.
func eachMember(decoder *json.Decoder, fn func(key string) error) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return skipRest(decoder, token)
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("object key is not a string")
		}
		if err := fn(key); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

// eachElement is eachMember for an array; fn must consume one element.
func eachElement(decoder *json.Decoder, fn func() error) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return skipRest(decoder, token)
	}
	for decoder.More() {
		if err := fn(); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func skipValue(decoder *json.Decoder) error {
	var value json.RawMessage
	return decoder.Decode(&value)
}

// skipRest consumes the rest of a value whose first token was already read.
func skipRest(decoder *json.Decoder, first json.Token) error {
	delim, ok := first.(json.Delim)
	if !ok || (delim != '{' && delim != '[') {
		return nil
	}
	for depth := 1; depth > 0; {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if d, ok := token.(json.Delim); ok {
			if d == '{' || d == '[' {
				depth++
			} else {
				depth--
			}
		}
	}
	return nil
}

// verifyExposed checks that the edited text still parses and that exactly
// the lists it meant to change now name the new agent instead of the old.
func verifyExposed(data []byte, old, name string, peers []string) error {
	var got struct {
		P2P *struct {
			Peers map[string]struct {
				Expose []string `json:"expose"`
			} `json:"peers"`
		} `json:"p2p"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		return fmt.Errorf("the edit would not parse: %w", err)
	}
	if got.P2P == nil {
		return errors.New("the edit lost the p2p section")
	}
	for _, peer := range peers {
		expose := got.P2P.Peers[peer].Expose
		if slices.Contains(expose, old) || slices.Contains(expose, p2p.TreeExpose+old) ||
			!(slices.Contains(expose, name) || slices.Contains(expose, p2p.TreeExpose+name)) {
			return fmt.Errorf("the edit did not carry peer %s over", peer)
		}
	}
	return nil
}

// yamlExposing names the peers of a YAML config whose expose lists name old.
func yamlExposing(data []byte, old string) []string {
	var got struct {
		P2P *struct {
			Peers map[string]struct {
				Expose []string `yaml:"expose"`
			} `yaml:"peers"`
		} `yaml:"p2p"`
	}
	if yaml.Unmarshal(data, &got) != nil || got.P2P == nil {
		return nil
	}
	var peers []string
	for peer, p := range got.P2P.Peers {
		if slices.Contains(p.Expose, old) || slices.Contains(p.Expose, p2p.TreeExpose+old) {
			peers = append(peers, peer)
		}
	}
	slices.Sort(peers)
	return peers
}

func joinNames(names []string) string {
	var out bytes.Buffer
	for i, name := range names {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(name)
	}
	return out.String()
}
