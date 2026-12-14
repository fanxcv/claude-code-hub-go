package dataplane

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/specialsettings"
)

// 响应侧方言回译：上游线 → 客户端线。
//
// 为什么必须有这一层：转换生效时上游回答的是**目标线**方言，而客户端按自己的方言解析。
// 不回译就等于把 Responses 的正文塞给 Anthropic 客户端，客户端必然解析失败——这比内存与
// 性能更硬，是「能否切换」的前置条件（对应 Node 的 protocol-response-converter.ts）。
//
// 与请求侧严格成对：请求侧把客户端方言编码为目标线，本层把上游的目标线解回客户端方言。
//
// 四条纪律（与 Node 同构）：
//  1. 计划未施加转换（原生直通）时零开销直接返回，不引入任何行为变化；
//  2. 转换失败一律兜底为「原样透传」并留痕，绝不把一条正常响应打挂；
//  3. 非 2xx 不转换：错误体保持上游原样，错误整形不是本层职责；
//  4. 流式只包一层**逐帧**转换器，绝不整流缓冲（TTFT 与单流驻留都依赖这一点）。
type responseConversion struct {
	upstream convert.WireProtocol
	client   convert.WireProtocol
	ctx      convert.ConvertCtx
}

// newResponseConversion 按本次尝试的计划建响应侧转换器；不该转换时返回 nil。
//
// placeholderThinkingSignature 是占位思考签名开关（CCH_THINKING_SIGNATURE_PLACEHOLDER，
// 默认开）：思考来自 chat/responses 线上游时，Anthropic 客户端拿到的块本就无签名，
// 开了它客户端才能显示思考（见 convert/thinking_placeholder.go）。
func newResponseConversion(
	plan *forward.Plan,
	format convert.ClientFormat,
	model string,
	stream bool,
	placeholderThinkingSignature bool,
) *responseConversion {
	if plan == nil || plan.Conversion == nil {
		return nil
	}
	return &responseConversion{
		upstream: plan.Conversion.TargetProtocol,
		client:   plan.Conversion.ClientProtocol,
		ctx: convert.ConvertCtx{
			ClientFormat:                 format,
			TargetProto:                  plan.Conversion.TargetProtocol,
			Model:                        model,
			Stream:                       stream,
			FromWireToolName:             toolNameRestoreHook(plan.ToolNameRestore),
			PlaceholderThinkingSignature: placeholderThinkingSignature,
		},
	}
}

// applyNonStream 把非流式正文回译成客户端方言。
//
// parse 是本请求正文的解析结果（见 parseNonStreamBody）：结算已经解过一次，这里直接复用。
// 调用方只在「待回译字节与 parse.body 逐字节相同」时才可传它进来——修复器改过字节就必须重解
// （见 RequestState.nonStreamParseFor）。
//
// 返回 false 表示保持上游正文原样（含转换失败与形状不可解两种情况）；调用方据此决定
// 是否重写 content-type 与 content-length。第三值是本次解码与编码的**合并损失**（两段都是
// direction=response），调用方据此写协议转换损失审计。
func (c *responseConversion) applyNonStream(body []byte, parse *nonStreamParse) ([]byte, bool, *convert.LossReport) {
	if c == nil || len(body) == 0 {
		return body, false, nil
	}
	if parse == nil || !parse.object || parse.decoded == nil {
		// 合法 JSON 但非对象（数组/标量）、非法 JSON 或协议无解码器：无形状可解，原样透传。
		return body, false, nil
	}
	encoded, ok := convert.EncodeResponse(c.client, parse.decoded, c.ctx)
	if !ok || encoded.Body == nil {
		return body, false, nil
	}
	// 直接产字节：经 MarshalCompact 中转会多造一份全量 string 再为 []byte(...) 拷一次
	// （同一份正文瞬时三份，见 convert.AppendCompact 的注释）。起始容量与
	// Value.MarshalCompact 相同，避免 append 过程中的反复扩容。
	return encoded.Body.AppendCompact(make([]byte, 0, 256)), true, mergeResponseLoss(parse.loss, encoded.Loss)
}

// nonStreamParse 是一次请求内对非流式上游正文的**唯一**解析结果。
//
// 为什么要有它：同一份字节此前被解两遍——结算要用量与上游模型名（nonStreamFacts），
// 交付要枢纽响应做方言回译（applyNonStream），两处各自 ParseJSON + DecodeResponse 一遍；
// 而回译那条路把 Decode/Encode 的损失集直接丢掉了（响应侧损失因此从未进过审计）。
// 现在结算解一次，**仅当真实跨线回译**时把结果留在请求状态上，交付按字节复用并在消费后
// 解除引用（见 nonStreamParseFor 与 responseConversionApplies）。
//
// 生命周期严格等于一次请求：它挂在 RequestState 上，绝不跨请求复用（否则会把上一份正文的
// 用量或形状带到下一份上）。
type nonStreamParse struct {
	// body 是解析时的字节。复用判据是逐字节相同，不是「同一个请求」。
	body []byte
	// object 表示顶层是对象：非对象没有可回译的形状（与 applyNonStream 的判据同源）。
	object bool
	// decoded 是解码后的枢纽响应；nil 表示正文不可解（空正文、非法 JSON 或协议无解码器）。
	decoded *convert.Response
	// loss 是**解码侧**的损失（编码侧的损失在回译时另取，见 applyNonStream）。
	loss convert.LossReport
}

// parseNonStreamBody 解一次非流式上游正文，返回结果恒非 nil（即使正文不可解）。
//
// 返回非 nil 是为了让「本请求还没解过」与「解过但不可解」可区分：前者要重解，后者不必。
//
// 解码 ctx 只带工具名还原钩子，**不带**模型兜底（ConvertCtx.Model）：账务要的是上游正文里的
// 原值，客户端模型名不能替上游作答（见 facts）。工具名还原只影响响应里的工具名，不影响
// 用量与模型，故同一份解码结果可以同时供账务与回译用。
func parseNonStreamBody(plan *forward.Plan, body []byte) *nonStreamParse {
	parse := &nonStreamParse{body: body}
	if plan == nil || len(body) == 0 {
		return parse
	}
	value, err := convert.ParseJSON(body)
	if err != nil || value == nil {
		return parse
	}
	parse.object = value.IsObject()
	decoded, ok := convert.DecodeResponse(plan.Protocol, value, convert.ConvertCtx{
		FromWireToolName: toolNameRestoreHook(plan.ToolNameRestore),
	})
	if !ok || decoded.Value == nil {
		return parse
	}
	parse.decoded = decoded.Value
	parse.loss = decoded.Loss
	return parse
}

// facts 给出账务口径的用量与上游实际模型名。
//
// 用量为空时返回 nil：绝不按 0 写行，否则「上游没报」与「真的零用量」会混成同一列。
func (p *nonStreamParse) facts() (*convert.Usage, string) {
	if p == nil || p.decoded == nil {
		return nil, ""
	}
	usage := p.decoded.Usage
	if usage.IsEmpty() {
		// 解码器对「无 usage 对象」与「usage 里全是 null」都给出非 nil 的空结构，
		// 故以 IsEmpty 判定，而不是非 nil。
		usage = nil
	}
	return usage, p.decoded.Model
}

// nonStreamParseFor 给出 body 这段字节的解析结果：本请求已经解过就复用，否则就地解一次。
//
// 修复器（fixNonStreamBody）在上游字节上改过内容之后，先前的解析结果描述的是另一份字节，
// 拿它回译会把已修复的内容又写回客户端——故复用判据是逐字节相同。
func (s *RequestState) nonStreamParseFor(plan *forward.Plan, body []byte) *nonStreamParse {
	if s != nil && s.nonStream != nil && bytes.Equal(s.nonStream.body, body) {
		return s.nonStream
	}
	return parseNonStreamBody(plan, body)
}

// mergeResponseLoss 合并响应回译两段（上游线解码 + 客户端线编码）的损失。
//
// 两段都记 direction=response：解码丢的是「上游回了但枢纽读不懂的东西」，编码丢的是
// 「客户端线没有承载位的东西」，对使用者是同一件事——回来的正文有损失。
func mergeResponseLoss(decoded, encoded convert.LossReport) *convert.LossReport {
	entries := make([]convert.LossEntry, 0, len(decoded.Entries)+len(encoded.Entries))
	entries = append(entries, decoded.Entries...)
	entries = append(entries, encoded.Entries...)
	return &convert.LossReport{Entries: entries}
}

// responseLossAuditTimeout 是响应侧损失审计写入的上限（流式与非流式共用同一个口径）。
//
// WithoutCancel 只脱开取消、不脱开截止时间：客户端中断恰好是响应侧损失最常发生的场景，
// 但一次卡在连接池/DB 上的 UPDATE 不能无限占住交付的收尾路径。有界是必须的。
const responseLossAuditTimeout = time.Second

// recordResponseConversionLoss 写响应侧回译的损失审计（只在真有损失时）。
//
// 与请求侧那条同名条目（specialsettings.ConversionLossEntry）靠 direction 区分：请求侧记
// 「发出去的正文丢了什么」，本条记「回来的正文丢了什么」；同一个请求两段都可能丢东西，
// 故两条并存、互不覆盖。detail 一律不进条目（聚合口径见 ConversionLossEntry）。
//
// 时点由调用方保证在交付之后（非流式：最后一字节写出/flush 之后；流式：流结束），
// 故这里只负责「怎么写」：脱取消后套 1s 上界，慢写拖不住请求。
func (h *Handler) recordResponseConversionLoss(
	ctx context.Context,
	state *RequestState,
	plan *convert.ConversionPlan,
	loss *convert.LossReport,
) {
	entry := specialsettings.ConversionLossEntry(plan, loss)
	if entry == nil {
		return
	}
	entry["direction"] = "response"
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), responseLossAuditTimeout)
	defer cancel()
	h.appendResponseAudit(auditCtx, state, entry)
}

// newStreamPipe 建逐帧回译管道；本层缺任一端编解码器时不转换（不猜、不降级）。
func (c *responseConversion) newStreamPipe() (*convert.StreamPipe, bool) {
	if c == nil {
		return nil, false
	}
	return convert.NewStreamPipe(c.upstream, c.client, c.ctx)
}

// responseConversionApplies 判定本次交付是否会走跨线回译，与 writeForwardResult 的转换分支同源。
//
// 只有会走回译的请求才值得在结算时留下解析结果：原生直通、非 2xx 与压缩态都不建转换器，
// 留一份完整解析只会让整棵响应树白驻留到请求结束。
func responseConversionApplies(result *forward.Result) bool {
	return result != nil && result.Plan != nil && result.Plan.Conversion != nil &&
		isSuccessStatus(result.StatusCode) && !hasOpaqueContentEncoding(result.Headers)
}

// hasOpaqueContentEncoding 判定正文是否仍处于压缩态。
//
// 压缩字节喂给编解码器只会产出垃圾，故非 identity 一律跳过转换、原样透传。数据面按
// dial.ForceIdentityEncoding 要求上游不压缩，这里是防御性判定。
func hasOpaqueContentEncoding(header http.Header) bool {
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Encoding")))
	return encoding != "" && encoding != "identity"
}

// toolNameRestoreHook 把逆转表包成解码器用的钩子；空表返回 nil（解码器原样放行）。
func toolNameRestoreHook(table map[string]string) func(string) string {
	if len(table) == 0 {
		return nil
	}
	return func(name string) string {
		if original, ok := table[name]; ok {
			return original
		}
		return name
	}
}
