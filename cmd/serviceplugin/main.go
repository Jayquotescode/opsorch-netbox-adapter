// Command serviceplugin exposes the NetBox service provider to OpsOrch Core
// over its stdio JSON-RPC plugin contract. Core starts this binary, writes one
// {"method","config","payload"} object per request to stdin, and reads one
// {"result"} or {"error"} object per response from stdout.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	adapter "github.com/Jayquotescode/opsorch-netbox-adapter/service"
	"github.com/opsorch/opsorch-core/schema"
)

type rpcRequest struct {
	Method  string          `json:"method"`
	Config  map[string]any  `json:"config"`
	Payload json.RawMessage `json:"payload"`
}

type rpcResponse struct {
	Result any       `json:"result,omitempty"`
	Error  *rpcError `json:"error,omitempty"`
}

// rpcError is the error object OpsOrch Core v0.5+ expects. Core turns a code
// of bad_request or not_found into HTTP 400/404 and anything else into 502.
type rpcError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

var provider *adapter.Provider

func main() {
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req rpcRequest
		if err := dec.Decode(&req); err != nil {
			if !errors.Is(err, io.EOF) {
				writeErr(enc, err)
			}
			return
		}
		prov, err := ensureProvider(req.Config)
		if err != nil {
			writeErr(enc, err)
			continue
		}
		switch req.Method {
		case "service.query":
			var q schema.ServiceQuery
			if len(req.Payload) > 0 {
				if err := json.Unmarshal(req.Payload, &q); err != nil {
					writeErr(enc, fmt.Errorf("decode service.query payload: %w", err))
					continue
				}
			}
			res, err := prov.Query(context.Background(), q)
			if err != nil {
				writeErr(enc, err)
				continue
			}
			_ = enc.Encode(rpcResponse{Result: res})
		default:
			writeErr(enc, fmt.Errorf("unknown method: %s", req.Method))
		}
	}
}

// ensureProvider builds the provider once from the first config it receives.
func ensureProvider(cfg map[string]any) (*adapter.Provider, error) {
	if provider != nil {
		return provider, nil
	}
	p, err := adapter.New(cfg)
	if err != nil {
		return nil, err
	}
	provider = p
	return provider, nil
}

func writeErr(enc *json.Encoder, err error) {
	_ = enc.Encode(rpcResponse{Error: &rpcError{Message: err.Error()}})
}
