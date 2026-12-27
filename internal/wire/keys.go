package wire

import (
	"encoding/json"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
)

// KeysRequest is the request of all five keys-* app ops. Op selects the inner
// verb of `lugarn-keys phone <inner>`; Wire is the phone's object as unpadded
// base64url, passed through without being decoded.
type KeysRequest struct {
	Protocol  int64   `json:"protocol"`
	Op        OpName  `json:"op"`
	RequestID *string `json:"request_id,omitempty"`
	Wire      string  `json:"wire"`
}

// KeysWireResult answers keys-hello, keys-reply and keys-submit: the verb's one line.
type KeysWireResult struct {
	Wire string `json:"wire"`
}

// KeysItemsResult answers keys-events and keys-audit: the verb's lines, in order.
type KeysItemsResult struct {
	Items []string `json:"items"`
}

// MarshalJSON emits an empty array, never null, for no items.
func (v KeysItemsResult) MarshalJSON() ([]byte, error) {
	type plain KeysItemsResult
	if v.Items == nil {
		v.Items = []string{}
	}
	return json.Marshal(plain(v))
}

// KeysWaitRequest is keys-wait's request: the envelope and nothing else.
type KeysWaitRequest struct {
	Protocol  int64   `json:"protocol"`
	Op        OpName  `json:"op"`
	RequestID *string `json:"request_id,omitempty"`
}

// KeysWaitLine is one NDJSON line of keys-wait: a word, its end, or an error.
type KeysWaitLine interface{ keysWaitLine() }

// KeysWaitWordLine passes on one word the verb wrote. It's unsigned: it
// tells the phone only to go and look.
type KeysWaitWordLine struct {
	Type KeysWaitWord `json:"type"`
	At   model.Time   `json:"at"`
}

// KeysWaitEndLine is the last line of a keys-wait that reached ready and
// ended without an error.
type KeysWaitEndLine struct {
	Type   string      `json:"type"`
	At     model.Time  `json:"at"`
	Reason KeysWaitEnd `json:"reason"`
}

func (KeysWaitWordLine) keysWaitLine() {}
func (KeysWaitEndLine) keysWaitLine()  {}
func (WatchErrorLine) keysWaitLine()   {}

// DecodeKeysWaitLine decodes a closed keys-wait line by its type discriminator.
func DecodeKeysWaitLine(b []byte) (KeysWaitLine, error) {
	var tag struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b, &tag); err != nil {
		return nil, model.AsError(err)
	}
	var line KeysWaitLine
	switch tag.Type {
	case "end":
		line = new(KeysWaitEndLine)
	case "error":
		line = new(WatchErrorLine)
	default:
		if !KeysWaitWord(tag.Type).Valid() {
			return nil, model.NewError(model.ErrorInvalidRequest, "unknown keys-wait line type")
		}
		line = new(KeysWaitWordLine)
	}
	if err := model.DecodeStrict(b, line); err != nil {
		return nil, err
	}
	return line, nil
}
