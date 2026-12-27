package service

import (
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/types"
)

const cpaKimiGuardCode = "kimi_agent_context_not_supported"
const cpaKimiGuardMessage = "Kimi fallback cannot safely preserve this agent-message context. Use a compatible provider or a new verified plain-text task."

// MatchesCPAKimiGuardRoute binds trust to the selected channel's admin-owned
// setting AND the actual transport URL. It is not enabled by model names,
// client headers/body, upstream assertions, or responses from a redirected
// origin. Only OpenAI-compatible native /v1/responses is in this contract.
// HTTPS must retain certificate verification; literal loopback HTTP is also
// allowed for a co-located CPA or an isolated test. The configured base is an
// exact pin (no query, credentials, fragments, or ambiguous encoded paths).
func MatchesCPAKimiGuardRoute(channelType int, selectedBase, pinnedBase string, actual *url.URL, socket bool) bool {
	if channelType != constant.ChannelTypeOpenAI || pinnedBase == "" || selectedBase != pinnedBase || actual == nil || selectedBase == constant.ChannelBaseURLs[constant.ChannelTypeOpenAI] {
		return false
	}
	base, err := url.Parse(pinnedBase)
	if err != nil || base.Opaque != "" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.RawPath != "" || strings.TrimSpace(pinnedBase) != pinnedBase {
		return false
	}
	if base.Path != "" && (path.Clean(base.Path) != base.Path || strings.HasSuffix(base.Path, "/")) {
		return false
	}
	scheme := base.Scheme
	switch scheme {
	case "https":
		if common.TLSInsecureSkipVerify && !socket {
			return false
		}
	case "http":
		ip := net.ParseIP(base.Hostname())
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	default:
		return false
	}
	if socket {
		if scheme == "https" {
			scheme = "wss"
		} else {
			scheme = "ws"
		}
	}
	return actual.Scheme == scheme && actual.Host == base.Host && actual.User == nil && actual.Opaque == "" && actual.RawQuery == "" && !actual.ForceQuery && actual.Fragment == "" && actual.RawPath == "" && actual.Path == base.Path+"/v1/responses"
}

// CPAKimiGuardTerminalError classifies exactly the raw transport's structured
// 422 guard response from a verified selected route. Return a new canonical
// redacted error rather than trusting arbitrary upstream text/metadata. Nil
// means ordinary retry/mapping behavior must be left unchanged. SkipRetry
// also prevents auto-disable for this client-input incompatibility.
func CPAKimiGuardTerminalError(err *types.NewAPIError, trusted bool) *types.NewAPIError {
	if !trusted || err == nil || err.StatusCode != http.StatusUnprocessableEntity || err.GetErrorType() != types.ErrorTypeOpenAIError || err.GetErrorCode() != types.ErrorCode(cpaKimiGuardCode) {
		return nil
	}
	raw, ok := err.RelayError.(types.OpenAIError)
	code, codeOK := raw.Code.(string)
	if !ok || !codeOK || code != cpaKimiGuardCode || raw.Type != "invalid_request_error" || raw.Param != "input" {
		return nil
	}
	return types.WithOpenAIError(types.OpenAIError{
		Type: "invalid_request_error", Code: cpaKimiGuardCode, Param: "input", Message: cpaKimiGuardMessage,
	}, http.StatusUnprocessableEntity, types.ErrOptionWithSkipRetry())
}
