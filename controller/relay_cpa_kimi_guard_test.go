package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type cpaGuardFixtureTransport func(*http.Request) (*http.Response, error)

func (f cpaGuardFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Actual controller RetryParam/getChannel, in-memory channel/ability DB, actual
// Responses adaptor and error parser. The only fake is the transport; no socket,
// live token, model, provider, or environment is touched.
func TestRelayCPAKimiGuardActualChannelController(t *testing.T) {
	const fixtureModel = "dot-cpa-kimi-guard-fixture"
	const guard = `{"error":{"message":"SYNTHETIC_UNTRUSTED_TEXT","type":"invalid_request_error","code":"kimi_agent_context_not_supported","param":"input"}}`
	const ordinary = `{"error":{"message":"ordinary synthetic 422","type":"invalid_request_error","code":"ordinary","param":"input"}}`
	const sanitizedProvider = `{"error":{"message":"Upstream returned a reserved local error code.","type":"upstream_error","code":"upstream_error","param":null}}`
	const rate = `{"error":{"message":"synthetic primary unavailable","type":"rate_limit_error","code":"rate_limit"}}`
	const success = `{"id":"resp_fixture","object":"response","status":"completed","model":"dot-cpa-kimi-guard-fixture","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

	originalDB, originalLogDB := model.DB, model.LOG_DB
	oldRetry, oldMemory, oldRedis, oldLog, oldErrLog, oldAuto := common.RetryTimes, common.MemoryCacheEnabled, common.RedisEnabled, common.LogConsumeEnabled, constant.ErrorLogEnabled, common.AutomaticDisableChannelEnabled
	oldDisableRanges := operation_setting.AutomaticDisableStatusCodeRanges
	oldPrice := ratio_setting.GetModelPriceCopy()
	oldFree := operation_setting.GetQuotaSetting().EnableFreeModelPreConsume
	t.Cleanup(func() {
		model.DB = originalDB
		model.LOG_DB = originalLogDB
		common.RetryTimes = oldRetry
		common.MemoryCacheEnabled = oldMemory
		common.RedisEnabled = oldRedis
		common.LogConsumeEnabled = oldLog
		constant.ErrorLogEnabled = oldErrLog
		common.AutomaticDisableChannelEnabled = oldAuto
		operation_setting.AutomaticDisableStatusCodeRanges = oldDisableRanges
		operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = oldFree
		b, _ := json.Marshal(oldPrice)
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(b)))
	})
	db := setupModelListControllerTestDB(t)
	common.RetryTimes = 2
	common.MemoryCacheEnabled = false
	common.RedisEnabled = false
	common.LogConsumeEnabled = false
	constant.ErrorLogEnabled = false
	common.AutomaticDisableChannelEnabled = true
	operation_setting.AutomaticDisableStatusCodeRanges = []operation_setting.StatusCodeRange{{Start: 422, End: 422}}
	operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = false
	prices := ratio_setting.GetModelPriceCopy()
	prices[fixtureModel] = 0
	b, _ := json.Marshal(prices)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(b)))
	service.InitHttpClient()
	client := service.GetHttpClient()
	oldTransport := client.Transport
	t.Cleanup(func() { client.Transport = oldTransport })
	const firstBase = "http://127.0.0.1:19031"
	const strictBase = "http://127.0.0.1:19032"
	const alternateBase = "http://127.0.0.1:19033"
	cases := []struct {
		name          string
		pin           string
		stream        bool
		middleStatus  int
		middleBody    string
		redirect      bool
		wantStatus    int
		wantHops      []string
		wantKimiCalls int
	}{
		{"blocked_nonstream", strictBase, false, 422, guard, false, 422, []string{"19031", "19032"}, 0},
		{"blocked_stream", strictBase, true, 422, guard, false, 422, []string{"19031", "19032"}, 0},
		{"safe_control", strictBase, false, 200, success, false, 200, []string{"19031", "19032"}, 1},
		{"spoof_unpinned", "", false, 422, guard, false, 200, []string{"19031", "19032", "19033"}, 1},
		{"spoof_wrong_selected_base", firstBase, false, 422, guard, false, 200, []string{"19031", "19032", "19033"}, 1},
		{"spoof_redirected_final_origin", strictBase, false, 422, guard, true, 200, []string{"19031", "19032", "19033"}, 1},
		{"ordinary_422", strictBase, false, 422, ordinary, false, 200, []string{"19031", "19032", "19033"}, 1},
		{"sanitized_provider_spoof_on_pinned_cpa", strictBase, false, 422, sanitizedProvider, false, 200, []string{"19031", "19032", "19033"}, 1},
		{"wrong_raw_status_mapping", strictBase, false, 400, guard, false, 200, []string{"19031", "19032", "19033"}, 1},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.Exec("DELETE FROM abilities").Error)
			require.NoError(t, db.Exec("DELETE FROM channels").Error)
			group := "default"
			priorities := []int64{30, 20, 10}
			bases := []string{firstBase, strictBase, alternateBase}
			channels := make([]model.Channel, 3)
			for j, base := range bases {
				id := 100 + i*10 + j
				ban := 0
				if j == 1 && tc.wantStatus == 422 {
					ban = 1
				}
				priority := priorities[j]
				channel := model.Channel{Id: id, Type: constant.ChannelTypeOpenAI, Name: fmt.Sprintf("synthetic-%d", j), Key: "synthetic-not-a-key", Status: common.ChannelStatusEnabled, BaseURL: common.GetPointer(base), Models: fixtureModel, Group: group, Priority: &priority, AutoBan: &ban}
				if j == 1 {
					channel.SetOtherSettings(dto.ChannelOtherSettings{CPAKimiSemanticGuardBaseURL: tc.pin})
					channel.StatusCodeMapping = common.GetPointer(`{"422":"429","400":"422"}`)
				}
				require.NoError(t, db.Create(&channel).Error)
				require.NoError(t, db.Create(&model.Ability{Group: group, Model: fixtureModel, ChannelId: id, Enabled: true, Priority: &priority, Weight: 1}).Error)
				channels[j] = channel
			}
			var hops []string
			kimiCalls := 0
			client.Transport = cpaGuardFixtureTransport(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, "/v1/responses", req.URL.Path)
				hops = append(hops, req.URL.Port())
				status, body := 0, ""
				responseReq := req
				switch req.URL.Port() {
				case "19031":
					status, body = 429, rate
				case "19032":
					status, body = tc.middleStatus, tc.middleBody
					if status == 200 {
						kimiCalls++
					}
					if tc.redirect {
						responseReq = req.Clone(req.Context())
						responseReq.URL, _ = url.Parse("http://127.0.0.1:19199/v1/responses")
					}
				case "19033":
					status, body = 200, success
					kimiCalls++
				default:
					t.Fatalf("unexpected synthetic transport destination: %s", req.URL)
					return nil, fmt.Errorf("unexpected destination")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: responseReq}, nil
			})
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"%s","input":"fixture only","stream":%t}`, fixtureModel, tc.stream)))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("X-CPA-Kimi-Semantic-Guard-Base-URL", strictBase) // never a trust source
			common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
			common.SetContextKey(c, constant.ContextKeyUserGroup, group)
			common.SetContextKey(c, constant.ContextKeyTokenGroup, group)
			common.SetContextKey(c, constant.ContextKeyUserId, 1)
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channels[0], fixtureModel))
			defer common.CleanupBodyStorage(c)
			Relay(c, types.RelayFormatOpenAIResponses)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			require.Equal(t, tc.wantHops, hops)
			require.Equal(t, tc.wantKimiCalls, kimiCalls)
			if tc.wantStatus == 422 {
				require.Contains(t, w.Body.String(), "kimi_agent_context_not_supported")
				require.NotContains(t, w.Body.String(), "SYNTHETIC_UNTRUSTED_TEXT")
				var channel model.Channel
				require.NoError(t, db.First(&channel, channels[1].Id).Error)
				require.Equal(t, common.ChannelStatusEnabled, channel.Status)
			}
			t.Logf("actual controller hops=%v fake_kimi_calls=%d status=%d", hops, kimiCalls, w.Code)
		})
	}
}
