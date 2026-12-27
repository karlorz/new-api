package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// Real New API WebSocket controller and first-frame selection/retry loop. All
// upstream peers are local fixtures in a disposable Linux VM with no NIC.
func TestRelayCPAKimiGuardWebSocketController(t *testing.T) {
	if os.Getenv("DOT_KIMI_TEST_LOOPBACK") != "1" {
		t.Skip("requires isolated no-NIC Linux guest loopback")
	}
	const fixtureModel = "dot-cpa-kimi-ws-fixture"
	const primary = `{"type":"error","status":429,"error":{"message":"synthetic rate","type":"rate_limit_error","code":"rate_limit"}}`
	const guard = `{"type":"error","status":422,"error":{"message":"SYNTHETIC_UNTRUSTED_WS_TEXT","type":"invalid_request_error","code":"kimi_agent_context_not_supported","param":"input"}}`
	const ordinary = `{"type":"error","status":422,"error":{"message":"ordinary","type":"invalid_request_error","code":"ordinary","param":"input"}}`
	const sanitizedProvider = `{"type":"error","status":422,"error":{"message":"Upstream returned a reserved local error code.","type":"upstream_error","code":"upstream_error","param":null}}`
	const safe = `{"type":"response.completed","response":{"id":"resp_fixture","object":"response","status":"completed","model":"dot-cpa-kimi-ws-fixture","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldRetry, oldMem, oldRedis, oldLog, oldErrLog, oldAuto := common.RetryTimes, common.MemoryCacheEnabled, common.RedisEnabled, common.LogConsumeEnabled, constant.ErrorLogEnabled, common.AutomaticDisableChannelEnabled
	oldDisable := operation_setting.AutomaticDisableStatusCodeRanges
	oldFree := operation_setting.GetQuotaSetting().EnableFreeModelPreConsume
	oldPrice := ratio_setting.GetModelPriceCopy()
	oldAffinity := operation_setting.GetChannelAffinitySetting().Enabled
	oldRate := setting.ModelRequestRateLimitEnabled
	t.Cleanup(func() {
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.RetryTimes = oldRetry
		common.MemoryCacheEnabled = oldMem
		common.RedisEnabled = oldRedis
		common.LogConsumeEnabled = oldLog
		constant.ErrorLogEnabled = oldErrLog
		common.AutomaticDisableChannelEnabled = oldAuto
		operation_setting.AutomaticDisableStatusCodeRanges = oldDisable
		operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = oldFree
		operation_setting.GetChannelAffinitySetting().Enabled = oldAffinity
		setting.ModelRequestRateLimitEnabled = oldRate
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
	operation_setting.GetChannelAffinitySetting().Enabled = false
	setting.ModelRequestRateLimitEnabled = false
	prices := ratio_setting.GetModelPriceCopy()
	prices[fixtureModel] = 0
	b, _ := json.Marshal(prices)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(b)))
	cases := []struct {
		name, middle  string
		pin           bool
		wantStatus    int
		wantHops      []int
		wantKimiCalls int
	}{
		{"blocked", guard, true, 422, []int{0, 1}, 0},
		{"safe", safe, true, 0, []int{0, 1}, 1},
		{"unpinned_spoof", guard, false, 0, []int{0, 1, 2}, 1},
		{"ordinary_422", ordinary, true, 0, []int{0, 1, 2}, 1},
		{"sanitized_provider_spoof_on_pinned_cpa", sanitizedProvider, true, 0, []int{0, 1, 2}, 1},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.Exec("DELETE FROM abilities").Error)
			require.NoError(t, db.Exec("DELETE FROM channels").Error)
			var mu sync.Mutex
			hops := []int{}
			kimiCalls := 0
			peers := []*httptest.Server{}
			frames := []string{primary, tc.middle, safe}
			for j, frame := range frames {
				idx := j
				reply := frame
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/responses" {
						http.NotFound(w, r)
						return
					}
					up := websocket.Upgrader{}
					ws, err := up.Upgrade(w, r, nil)
					if err != nil {
						t.Errorf("fixture upgrade: %v", err)
						return
					}
					defer ws.Close()
					_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
					_, payload, err := ws.ReadMessage()
					if err != nil {
						t.Errorf("fixture read: %v", err)
						return
					}
					if !strings.Contains(string(payload), "response.create") {
						t.Error("missing create frame")
						return
					}
					mu.Lock()
					hops = append(hops, idx)
					if reply == safe {
						kimiCalls++
					}
					mu.Unlock()
					if err = ws.WriteMessage(websocket.TextMessage, []byte(reply)); err != nil {
						t.Errorf("fixture write: %v", err)
						return
					}
					if reply == safe {
						_, _, _ = ws.ReadMessage()
					}
				}))
				peers = append(peers, server)
				t.Cleanup(server.Close)
			}
			for j, peer := range peers {
				priority := int64(30 - j*10)
				ban := 0
				if j == 1 && tc.wantStatus == 422 {
					ban = 1
				}
				id := 300 + i*10 + j
				ch := model.Channel{Id: id, Type: constant.ChannelTypeOpenAI, Name: fmt.Sprintf("ws-fixture-%d", j), Key: "synthetic-not-a-secret", Status: common.ChannelStatusEnabled, BaseURL: common.GetPointer(peer.URL), Models: fixtureModel, Group: "default", Priority: &priority, AutoBan: &ban}
				if j == 1 && tc.pin {
					ch.SetOtherSettings(dto.ChannelOtherSettings{CPAKimiSemanticGuardBaseURL: peer.URL})
				}
				if j == 1 {
					ch.StatusCodeMapping = common.GetPointer(`{"422":"429"}`)
				}
				require.NoError(t, db.Create(&ch).Error)
				require.NoError(t, db.Create(&model.Ability{Group: "default", Model: fixtureModel, ChannelId: id, Enabled: true, Priority: &priority, Weight: 1}).Error)
			}
			r := gin.New()
			r.GET("/v1/responses", func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUserId, 1)
				ResponsesWebSocket(c)
			})
			server := httptest.NewServer(r)
			defer server.Close()
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{"X-CPA-Kimi-Semantic-Guard-Base-URL": {peers[1].URL}})
			require.NoError(t, err)
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
			require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.create","event_id":"fixture-turn","model":"%s","input":"synthetic"}`, fixtureModel))))
			_, payload, err := ws.ReadMessage()
			require.NoError(t, err)
			var event struct {
				Type    string
				Status  int
				EventID string `json:"event_id"`
				Error   struct{ Code, Param string }
			}
			require.NoError(t, json.Unmarshal(payload, &event))
			require.Equal(t, tc.wantStatus, event.Status, string(payload))
			if tc.wantStatus == 422 {
				require.Equal(t, "error", event.Type)
				require.Equal(t, "fixture-turn", event.EventID)
				require.Equal(t, "kimi_agent_context_not_supported", event.Error.Code)
				require.Equal(t, "input", event.Error.Param)
				require.NotContains(t, string(payload), "SYNTHETIC_UNTRUSTED_WS_TEXT")
				var ch model.Channel
				require.NoError(t, db.First(&ch, 301+i*10).Error)
				require.Equal(t, common.ChannelStatusEnabled, ch.Status)
			} else {
				require.Equal(t, "response.completed", event.Type)
			}
			mu.Lock()
			gotHops := append([]int(nil), hops...)
			gotCalls := kimiCalls
			mu.Unlock()
			require.Equal(t, tc.wantHops, gotHops)
			require.Equal(t, tc.wantKimiCalls, gotCalls)
			t.Logf("real WS controller hops=%v fake_kimi_calls=%d status=%d", gotHops, gotCalls, event.Status)
		})
	}
}
