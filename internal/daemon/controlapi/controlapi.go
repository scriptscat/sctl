// Package controlapi 实现 daemon listener 上的本机内部控制 API(/control/*)。
//
// 它是守卫侧的 controller 层:只做协议转换(HTTP/JSON ↔ 桥接调用)与控制令牌鉴权,一切有状态
// 逻辑交给 Bridge。扁平信任下控制令牌是唯一传输闸门:带令牌即拥有全部能力,不再逐客户端令牌 /
// scope 判定;调用方自报的客户端标签只用于审计归因。与扩展 WS 面共用同一 listener、走独立路径;
// 除 /control/health 外均要求控制令牌。请求/响应 DTO 与前端共享,见 internal/client/control。
package controlapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/scriptscat/sctl/internal/client/control"
	"github.com/scriptscat/sctl/internal/daemon/bridge"
	"github.com/scriptscat/sctl/internal/daemon/cdpendpoint"
	"github.com/scriptscat/sctl/internal/daemon/page"
	"github.com/scriptscat/sctl/internal/pkg/audit"
	"github.com/scriptscat/sctl/internal/pkg/protocol"
	"github.com/scriptscat/sctl/internal/pkg/protocol/generated"
)

// Bridge 是控制 API 依赖的守卫侧能力面,由 *bridge.Server 实现。
// 收窄到这几个方法既是为了让本包能独立测试,也是为了标明控制 API 不该碰 WS 连接状态。
type Bridge interface {
	Version() string
	Action(name string) (protocol.Action, bool)
	ExtConnected() bool
	AuditSnapshot() []audit.Event
	Call(ctx context.Context, req bridge.Request) (bridge.Response, error)
	BeginEnrollment() (string, error)
	// Instances 列出所有已配对的浏览器实例(在线与离线),按名称排序。
	Instances() []bridge.InstanceInfo
	// ForgetInstance 按精确名称(优先,与目标选择一致)或精确实例 ID 删除一个已配对浏览器实例的密钥与登记,
	// 若它在线则断开其连接;不匹配任何已配对实例时返回 bridge.ErrInstanceNotFound。
	ForgetInstance(ref string) error
	// ScriptCatInstances 列出所有已配对的 ScriptCat 实例(在线与离线),按名称排序;pairing.key 仍在时含保留名
	// scriptcat 的老版一行。
	ScriptCatInstances() ([]bridge.InstanceInfo, error)
	// ForgetScriptCat 按名称或完整实例 ID 删除一个 ScriptCat 实例的密钥与登记(scriptcat 删除 pairing.key),
	// 在线则断开;不匹配任何实例时返回 bridge.ErrScriptCatNotFound。
	ForgetScriptCat(ref string) error
}

// Page 是控制 API 依赖的页面自动化能力面,由 *page.Manager 实现。
type Page interface {
	// Do 执行一次页面动作;调用方取消时返回 ctx 的错误,领域失败返回 *page.Error。
	Do(ctx context.Context, req page.Request) (json.RawMessage, error)
}

// CDPEndpoints 是控制 API 依赖的原始 CDP 端点能力面,由 *cdpendpoint.Manager 实现。
// host 是调用方连到 daemon 用的地址,端点地址用它拼出,调用方一定能连上。
type CDPEndpoints interface {
	Create(browser, host string, allowForeground *bool) (cdpendpoint.Snapshot, error)
	Status(browser, host string) (cdpendpoint.Snapshot, error)
	Close(ctx context.Context, browser string) (cdpendpoint.BrowserRef, bool, error)
}

// Handler 是控制 API 的处理器集合。
type Handler struct {
	bridge    Bridge
	page      Page
	endpoints CDPEndpoints
	token     string
	log       *zap.Logger
}

// New 构造控制 API。token 是 daemon 绑定端口后落盘的 0600 控制令牌;空令牌下除健康检查外全拒。
func New(b Bridge, p Page, e CDPEndpoints, token string, log *zap.Logger) *Handler {
	if log == nil {
		log = zap.NewNop()
	}
	return &Handler{bridge: b, page: p, endpoints: e, token: token, log: log}
}

// Register 把控制 API 挂到 daemon listener 的 mux 上。
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc(control.PathHealth, h.health)
	mux.HandleFunc(control.PathCall, h.guard(h.call))
	mux.HandleFunc(control.PathStatus, h.guard(h.status))
	mux.HandleFunc(control.PathEnroll, h.guard(h.enroll))
	mux.HandleFunc(control.PathBrowsers, h.guard(h.browsers))
	mux.HandleFunc(control.PathBrowserForget, h.guard(h.forgetBrowser))
	mux.HandleFunc(control.PathScriptCats, h.guard(h.scriptCats))
	mux.HandleFunc(control.PathScriptCatForget, h.guard(h.forgetScriptCat))
	mux.HandleFunc(control.PathPage, h.guard(h.pageAction))
	mux.HandleFunc(control.PathCDPEndpoint, h.guard(h.cdpEndpoint))
	mux.HandleFunc(control.PathCDPStatus, h.guard(h.cdpStatus))
	mux.HandleFunc(control.PathCDPClose, h.guard(h.cdpClose))
}

// guard 包装需要控制令牌的处理器:恒定时间校验 X-Sctl-Control-Token,不符即 401(无细节)。
func (h *Handler) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.authenticated(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (h *Handler) authenticated(r *http.Request) bool {
	got := r.Header.Get(control.HeaderControlToken)
	if h.token == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(h.token), []byte(got)) == 1
}

func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, control.HealthResult{OK: true, Version: h.bridge.Version()})
}

func (h *Handler) status(w http.ResponseWriter, _ *http.Request) {
	events := h.bridge.AuditSnapshot()
	scriptCats, err := h.bridge.ScriptCatInstances()
	if err != nil {
		h.log.Error("failed to list ScriptCat instances", zap.Error(err))
		writeControlError(w, bridge.CodeInternal, "internal error")
		return
	}
	writeJSON(w, control.StatusResult{
		DaemonVersion: h.bridge.Version(),
		ExtConnected:  h.bridge.ExtConnected(),
		SecurityCount: len(events),
		Security:      events,
		Browsers:      toBrowserInfos(h.bridge.Instances()),
		ScriptCats:    toScriptCatInfos(scriptCats),
	})
}

// scriptCats 列出所有已配对的 ScriptCat 实例(在线与离线),含老版的保留名一行。
func (h *Handler) scriptCats(w http.ResponseWriter, _ *http.Request) {
	list, err := h.bridge.ScriptCatInstances()
	if err != nil {
		h.log.Error("failed to list ScriptCat instances", zap.Error(err))
		writeControlError(w, bridge.CodeInternal, "internal error")
		return
	}
	writeJSON(w, control.ScriptCatsResult{ScriptCats: toScriptCatInfos(list)})
}

// forgetScriptCat 删除一个 ScriptCat 实例的密钥与登记,若在线则断开其连接(bridge.ForgetScriptCat)。
func (h *Handler) forgetScriptCat(w http.ResponseWriter, r *http.Request) {
	var req control.ForgetScriptCatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Ref == "" {
		writeControlError(w, bridge.CodeInvalidRequest, "missing ScriptCat reference")
		return
	}
	switch err := h.bridge.ForgetScriptCat(req.Ref); {
	case err == nil:
		writeJSON(w, control.CallResult{OK: true})
	case errors.Is(err, bridge.ErrScriptCatNotFound):
		writeControlError(w, generated.ErrorCodeScriptcatNotFound, "no paired ScriptCat instance matches "+req.Ref)
	default:
		h.log.Error("failed to forget a ScriptCat instance", zap.String("ref", req.Ref), zap.Error(err))
		writeControlError(w, bridge.CodeInternal, "internal error")
	}
}

func toScriptCatInfos(instances []bridge.InstanceInfo) []control.ScriptCatInfo {
	browsers := toBrowserInfos(instances)
	out := make([]control.ScriptCatInfo, len(browsers))
	for i, b := range browsers {
		out[i] = control.ScriptCatInfo(b)
	}
	return out
}

// browsers 列出所有已配对的浏览器实例(在线与离线)。
func (h *Handler) browsers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, control.BrowsersResult{Browsers: toBrowserInfos(h.bridge.Instances())})
}

// forgetBrowser 删除一个已配对浏览器实例的密钥与登记,若在线则断开其连接(bridge.ForgetInstance)。
func (h *Handler) forgetBrowser(w http.ResponseWriter, r *http.Request) {
	var req control.ForgetBrowserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Ref == "" {
		writeControlError(w, bridge.CodeInvalidRequest, "missing browser reference")
		return
	}
	switch err := h.bridge.ForgetInstance(req.Ref); {
	case err == nil:
		writeJSON(w, control.CallResult{OK: true})
	case errors.Is(err, bridge.ErrInstanceNotFound):
		writeControlError(w, generated.ErrorCodeBrowserNotFound, "no paired browser instance matches "+req.Ref)
	default:
		// 调用方只拿到 INTERNAL_ERROR,真实原因(登记表写盘失败等)只能留在 daemon 日志里。
		h.log.Error("failed to forget a browser instance", zap.String("ref", req.Ref), zap.Error(err))
		writeControlError(w, bridge.CodeInternal, "internal error")
	}
}

// toBrowserInfos 把守卫侧的实例视图映射为控制 API 对外的 DTO(不直接暴露 bridge 类型)。
func toBrowserInfos(instances []bridge.InstanceInfo) []control.BrowserInfo {
	out := make([]control.BrowserInfo, 0, len(instances))
	for _, inst := range instances {
		out = append(out, control.BrowserInfo{
			ID:               inst.ID,
			Name:             inst.Name,
			Online:           inst.Online,
			Product:          inst.Product,
			ProductVersion:   inst.ProductVersion,
			ExtensionVersion: inst.ExtensionVersion,
			ConnectedAt:      inst.ConnectedAt,
		})
	}
	return out
}

// call 转发一次 bridge action:解析调用方自报标签(仅审计),再驱动阻塞的 Bridge.Call。
// 请求方(CLI/mcp)断开会取消 r.Context() → Call 向扩展发 $/cancelRequest 作废操作。
func (h *Handler) call(w http.ResponseWriter, r *http.Request) {
	var req control.CallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeControlError(w, bridge.CodeInvalidRequest, "malformed request body")
		return
	}
	// 内部方法(原始 CDP 中转)只由 daemon 内的组件经 Bridge 调用;对控制令牌持有者它们等同不存在。
	action, ok := h.bridge.Action(req.Action)
	if !ok || action.Internal {
		writeControlError(w, bridge.CodeInvalidRequest, "unknown action")
		return
	}
	// 确认必须在 daemon 转发前检查:只靠 CLI 的 --yes 时,MCP 和直接调用 /control/call 都能绕过。
	if action.Level == protocol.LevelConfirm && !confirmed(req.Input) {
		writeControlError(w, generated.ErrorCodeConfirmationRequired,
			req.Action+" requires explicit confirmation: pass --yes on the command line or confirm: true in the input")
		return
	}

	clientID := control.CLIClientID
	if label := r.Header.Get(control.HeaderClientLabel); label != "" {
		clientID = label
	}

	bridgeReq := bridge.Request{
		ClientID:  clientID,
		Action:    req.Action,
		Browser:   req.Browser,
		ScriptCat: req.ScriptCat,
		Input:     req.Input,
	}
	if req.ReportPending {
		// 请求方据此才提示「等待批准」:审批前的校验失败时不会有这一行。必须立刻冲刷,否则它会和结论一起到达。
		bridgeReq.OnPending = func() {
			writeJSON(w, control.CallResult{Pending: true})
			if err := http.NewResponseController(w).Flush(); err != nil {
				h.log.Debug("failed to flush the approval pending line", zap.Error(err))
			}
		}
	}
	resp, err := h.bridge.Call(r.Context(), bridgeReq)
	switch {
	case err == nil:
		res := control.CallResult{OK: resp.OK, Result: resp.Result}
		if resp.Error != nil {
			res.Error = &control.CallError{Code: resp.Error.Code, Message: resp.Error.Message}
		}
		writeJSON(w, res)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// 请求方已断开(Ctrl-C / 超时),连接已消失,无需再写响应。
		return
	case errors.Is(err, bridge.ErrNotConnected):
		writeControlError(w, bridge.CodeInternal, "extension not connected")
	case errors.Is(err, bridge.ErrDisconnected):
		writeControlError(w, bridge.CodeOperationExpired, "extension connection lost, operation voided")
	default:
		var be *bridge.Error
		if errors.As(err, &be) {
			writeControlError(w, be.Code, be.Message)
			return
		}
		writeControlError(w, bridge.CodeInternal, "internal error")
	}
}

// confirmed 报告调用输入是否带 confirm: true。输入来自调用方、尚未经过方法 schema 校验,
// 不是对象或 confirm 不是布尔 true 都算未确认。
func confirmed(input json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return false
	}
	var confirm bool
	if err := json.Unmarshal(fields[protocol.ConfirmParam], &confirm); err != nil {
		return false
	}
	return confirm
}

// maxPageTimeoutMs 是 time.Duration 能表示的最大毫秒数。
const maxPageTimeoutMs = math.MaxInt64 / int(time.Millisecond)

// pageAction 执行一次页面动作。页面命令没有逐次人工审批(spec 设计决策 11),控制令牌即全部授权;
// 请求方断开会取消 r.Context(),正在执行的动作随之结束。
func (h *Handler) pageAction(w http.ResponseWriter, r *http.Request) {
	var req control.PageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeControlError(w, bridge.CodeInvalidRequest, "malformed request body")
		return
	}
	switch {
	case req.TabID != nil && *req.TabID < 0:
		writeControlError(w, bridge.CodeInvalidRequest, "tabId must not be negative")
		return
	case req.TimeoutMs < 0:
		writeControlError(w, bridge.CodeInvalidRequest, "timeoutMs must not be negative")
		return
	case req.TimeoutMs > maxPageTimeoutMs:
		// 换算成 time.Duration 会溢出成负数,动作随之悄悄退回默认超时。
		writeControlError(w, bridge.CodeInvalidRequest, "timeoutMs is too large")
		return
	}
	result, err := h.page.Do(r.Context(), page.Request{
		Action:   req.Action,
		Browser:  req.Browser,
		TabID:    req.TabID,
		Activate: req.Activate,
		Timeout:  time.Duration(req.TimeoutMs) * time.Millisecond,
		Input:    req.Input,
	})
	var pe *page.Error
	switch {
	case err == nil:
		writeJSON(w, control.CallResult{OK: true, Result: result})
	case errors.Is(err, context.Canceled):
		return
	case errors.As(err, &pe):
		writeControlError(w, pe.Code, pe.Message)
	default:
		h.log.Error("page action failed", zap.String("action", req.Action), zap.Error(err))
		writeControlError(w, bridge.CodeInternal, "internal error")
	}
}

// enroll 打开一次接入窗口并返回展示形配对码(供 sctl connect 在终端展示)。
func (h *Handler) enroll(w http.ResponseWriter, _ *http.Request) {
	display, err := h.bridge.BeginEnrollment()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, control.EnrollResult{Code: display})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeControlError(w http.ResponseWriter, code, message string) {
	writeJSON(w, control.CallResult{OK: false, Error: &control.CallError{Code: code, Message: message}})
}
