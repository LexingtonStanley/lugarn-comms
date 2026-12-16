package wire

import "encoding/json"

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
