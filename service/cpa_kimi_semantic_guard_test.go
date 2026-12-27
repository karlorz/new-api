package service

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

func TestCPAKimiGuardTrustBoundToActualSelectedURL(t *testing.T) {
	oldTLS := common.TLSInsecureSkipVerify
	common.TLSInsecureSkipVerify = false
	t.Cleanup(func() { common.TLSInsecureSkipVerify = oldTLS })
	const pin = "https://cpa-fixture.invalid"
	cases := []struct {
		name                     string
		typ                      int
		selected, pinned, actual string
		ws, want                 bool
	}{
		{"https native", constant.ChannelTypeOpenAI, pin, pin, pin + "/v1/responses", false, true},
		{"https websocket", constant.ChannelTypeOpenAI, pin, pin, "wss://cpa-fixture.invalid/v1/responses", true, true},
		{"loopback local CPA", constant.ChannelTypeOpenAI, "http://127.0.0.1:19888", "http://127.0.0.1:19888", "http://127.0.0.1:19888/v1/responses", false, true},
		{"explicit path", constant.ChannelTypeOpenAI, pin + "/cpa", pin + "/cpa", pin + "/cpa/v1/responses", false, true},
		{"default off", constant.ChannelTypeOpenAI, pin, "", pin + "/v1/responses", false, false},
		{"other selected channel", constant.ChannelTypeOpenAI, "https://other.invalid", pin, "https://other.invalid/v1/responses", false, false},
		{"redirect final origin", constant.ChannelTypeOpenAI, pin, pin, "https://other.invalid/v1/responses", false, false},
		{"uninvolved adapter", constant.ChannelTypeCodex, pin, pin, pin + "/v1/responses", false, false},
		{"different path", constant.ChannelTypeOpenAI, pin, pin, pin + "/v1/chat/completions", false, false},
		{"compact", constant.ChannelTypeOpenAI, pin, pin, pin + "/v1/responses/compact", false, false},
		{"query override", constant.ChannelTypeOpenAI, pin, pin, pin + "/v1/responses?dest=other", false, false},
		{"encoded path", constant.ChannelTypeOpenAI, pin, pin, pin + "/v1/%72esponses", false, false},
		{"wrong transport", constant.ChannelTypeOpenAI, pin, pin, pin + "/v1/responses", true, false},
		{"remote plaintext", constant.ChannelTypeOpenAI, "http://cpa-fixture.invalid", "http://cpa-fixture.invalid", "http://cpa-fixture.invalid/v1/responses", false, false},
		{"bad base userinfo", constant.ChannelTypeOpenAI, "https://actor@cpa-fixture.invalid", "https://actor@cpa-fixture.invalid", pin + "/v1/responses", false, false},
		{"third party default", constant.ChannelTypeOpenAI, constant.ChannelBaseURLs[constant.ChannelTypeOpenAI], constant.ChannelBaseURLs[constant.ChannelTypeOpenAI], constant.ChannelBaseURLs[constant.ChannelTypeOpenAI] + "/v1/responses", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.actual)
			require.NoError(t, err)
			require.Equal(t, tc.want, MatchesCPAKimiGuardRoute(tc.typ, tc.selected, tc.pinned, u, tc.ws))
		})
	}
	u, _ := url.Parse(pin + "/v1/responses")
	common.TLSInsecureSkipVerify = true
	require.False(t, MatchesCPAKimiGuardRoute(constant.ChannelTypeOpenAI, pin, pin, u, false))
}

func TestCPAKimiGuardExactTerminalClassification(t *testing.T) {
	oldAuto := common.AutomaticDisableChannelEnabled
	oldRanges := operation_setting.AutomaticDisableStatusCodeRanges
	common.AutomaticDisableChannelEnabled = true
	operation_setting.AutomaticDisableStatusCodeRanges = []operation_setting.StatusCodeRange{{Start: 422, End: 422}}
	t.Cleanup(func() {
		common.AutomaticDisableChannelEnabled = oldAuto
		operation_setting.AutomaticDisableStatusCodeRanges = oldRanges
	})
	fixture := types.OpenAIError{Message: "synthetic-untrusted-diagnostic", Type: "invalid_request_error", Code: "kimi_agent_context_not_supported", Param: "input"}
	cases := []struct {
		name    string
		trusted bool
		status  int
		modify  func(*types.OpenAIError)
		want    bool
	}{
		{"trusted exact", true, 422, nil, true}, {"untrusted same code", false, 422, nil, false},
		{"wrong raw status", true, 400, nil, false}, {"ordinary 422", true, 422, func(e *types.OpenAIError) { e.Code = "ordinary" }, false},
		{"wrong type", true, 422, func(e *types.OpenAIError) { e.Type = "upstream_error" }, false},
		{"wrong param", true, 422, func(e *types.OpenAIError) { e.Param = "temperature" }, false},
		{"numeric code", true, 422, func(e *types.OpenAIError) { e.Code = 422 }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture
			if tc.modify != nil {
				tc.modify(&f)
			}
			raw := types.WithOpenAIError(f, tc.status)
			terminal := CPAKimiGuardTerminalError(raw, tc.trusted)
			if !tc.want {
				require.Nil(t, terminal)
				require.False(t, types.IsSkipRetryError(raw))
				return
			}
			require.NotNil(t, terminal)
			require.Equal(t, http.StatusUnprocessableEntity, terminal.StatusCode)
			require.True(t, types.IsSkipRetryError(terminal))
			require.False(t, ShouldRetryRelayError(nil, terminal, 3))
			require.False(t, ShouldDisableChannel(terminal))
			require.False(t, strings.Contains(terminal.Error(), "synthetic-untrusted"))
			require.Equal(t, cpaKimiGuardCode, terminal.ToOpenAIError().Code)
			require.Equal(t, "input", terminal.ToOpenAIError().Param)
			require.False(t, types.IsSkipRetryError(raw))
		})
	}
}
