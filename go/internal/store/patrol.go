package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是「未终态自愈」的存储面，三个动作成对（协议的另一半在 patrol 包）：
//
//	存活续租  数据面把在途行的 updated_at 低速推到现在（RenewLiveRequests）；
//	候选过滤  巡检只取「建行年龄」与「活性年龄」双双过期的行（ListUnsettledRequests）；
//	条件补写  单条 CAS 再核双过期与扫描版本（RepairUnsettledIfStale）——续租在扫描之后
//	          发生就让它落败，绝不按建行年龄盲写。
//
// 两个年龄都按**库时钟**（now()）减：续租写的是库时钟，若用应用时钟算过期，两边的钟差
// 会被算进判定——钟差大于阈值时，一条刚续租过的活跃行也会被当成丢失行。
//
// updated_at 不在账本触发器（trg_upsert_usage_ledger）与 outbox 触发器
// （message_request_outbox_aiud）的 UPDATE OF 列清单里，续租因此不产生任何派生写入。

// UnsettledRequest 是一行「已开行但从未终态」的 message_request。
//
// 这一行的存在本身就是异常：开行在守卫链的 messageContext 步骤，终态由数据面写回；
// 两者之间进程被杀（滚动重启、部署、SIGKILL）就会留下 status_code IS NULL 且
// updated_at = created_at 的行。
type UnsettledRequest struct {
	ID        int64
	CreatedAt time.Time
	// UpdatedAt 是行的活性时间戳，取 COALESCE(updated_at, created_at)：老行的 updated_at
	// 可能为 NULL，回落到建行时间。它同时充当补写 CAS 的「扫描版本」。
	UpdatedAt time.Time
}

// UnsettledCursor 是「未终态行」分页的键游标。
//
// 为什么是 (created_at, id) 行值而不是单一 id：按 id 排序会让首轮从主键头部扫描，
// 而 NULL 行是极稀有的——那等于每轮全表扫。按 (created_at, id) 走
// idx_message_request_created_at_id_active 的索引序，配合年龄范围，每页都只读
// 「阈值之前」的那段。
//
// 成本缺口扫描（ListCostGapRequests）复用同一形状：它同样按 (created_at, id) 走同一索引，
// 且同样稀有，没有另立一种游标的理由。
type UnsettledCursor struct {
	CreatedAt time.Time
	ID        int64
}

// listUnsettledRequestsQuery 有意用行值比较而不是 OFFSET：行值比较在任一页返回空之前
// 严格推进，因此「修不好的行」不会把后续行永远挡住（OFFSET 分页会让失败行反复占据首页）。
//
// 双过期是活跃保护：created_at 证明「行开得够久」，updated_at 证明「没有任何实例在为它
// 续租」。只看向建行年龄会把仍在流中的长流补成终态，真实结算随后因终态谓词落败，
// 那次请求的用量与成本就永久丢了。
const listUnsettledRequestsQuery = `
SELECT id, created_at, COALESCE("updated_at", created_at)
FROM message_request
WHERE status_code IS NULL
  AND deleted_at IS NULL
  AND created_at < now() - ($1::bigint * interval '1 millisecond')
  AND COALESCE("updated_at", created_at) < now() - ($1::bigint * interval '1 millisecond')
  AND (created_at, id) > ($2, $3)
ORDER BY created_at ASC, id ASC
LIMIT $4`

// renewLiveRequestsQuery 是存活续租的唯一写点：一条语句续一批在途行。
//
// SET 列表必须保持只有 updated_at：账本与 outbox 都按 UPDATE OF 列清单触发，多写一列
// 就会凭空产生派生事件（账本重投影、outbox 假完成）。陈旧窗口让重复登记与多实例续租
// 退化成幂等空写；未终态/未删谓词让已结算的行不再被触碰。
const renewLiveRequestsQuery = `
UPDATE message_request
SET "updated_at" = now()
WHERE id = ANY($1)
  AND status_code IS NULL
  AND deleted_at IS NULL
  AND COALESCE("updated_at", created_at) < now() - ($2::bigint * interval '1 millisecond')`

// RenewLiveRequests 为一批在途行续租活性时间戳，返回实际被续租的行数。
//
// 走 control 分道：续租是后台低频写，不该排在 writer 分道（预算 1 条连接）上，
// 更不能挤占热路径的终态写入。ids 的上界由调用方按批切分保证（见 patrol 的活流续租器）。
func (p *Pools) RenewLiveRequests(
	ctx context.Context,
	ids []int64,
	staleAfter time.Duration,
) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if staleAfter <= 0 {
		return 0, errors.New("store: 续租的陈旧窗口必须为正")
	}
	pool, err := p.Control()
	if err != nil {
		return 0, err
	}
	tag, err := pool.Exec(ctx, renewLiveRequestsQuery, ids, staleAfter.Milliseconds())
	if err != nil {
		return 0, fmt.Errorf("store: 续租在途行失败: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// BuildRepairUnsettledQuery 生成补写终态的 CAS 语句与参数。
//
// 谓词缺一不可：id 认出扫描过的那一行；deleted_at IS NULL 与 status_code IS NULL 复刻
// 终态写的唯一赢家语义；两个过期窗口证明它现在仍值得补；seenUpdatedAt 是扫描时看到的
// 活性时间戳——扫描之后发生的任何续租都会改写它，本次补写于是落败，交给下一轮重新判定。
// 最后一个比较用 IS NOT DISTINCT FROM：两列都为 NULL 的老行两侧同为 NULL，等值比较会
// 恒假，而它仍能表达「没变过」。
func BuildRepairUnsettledQuery(
	id int64,
	patch DetailsPatch,
	staleAfter time.Duration,
	seenUpdatedAt time.Time,
) (string, []any) {
	clauses := patch.clauses()
	args := make([]any, 0, len(clauses)+3)
	assignments := []string{`"updated_at" = now()`}
	for _, clause := range clauses {
		args = append(args, clause.value)
		rhs := fmt.Sprintf("$%d%s", len(args), clause.cast)
		if clause.expr != "" {
			rhs = strings.ReplaceAll(clause.expr, "%s", rhs)
		}
		assignments = append(assignments, fmt.Sprintf("%s = %s", quoteColumn(clause.column), rhs))
	}
	args = append(args, id)
	idPos := len(args)
	args = append(args, staleAfter.Milliseconds())
	stalePos := len(args)
	args = append(args, seenUpdatedAt)
	seenPos := len(args)
	query := fmt.Sprintf(`UPDATE message_request SET %s
WHERE id = $%d
  AND deleted_at IS NULL
  AND status_code IS NULL
  AND created_at < now() - ($%d::bigint * interval '1 millisecond')
  AND COALESCE("updated_at", created_at) < now() - ($%d::bigint * interval '1 millisecond')
  AND COALESCE("updated_at", created_at) IS NOT DISTINCT FROM $%d
RETURNING id`,
		strings.Join(assignments, ", "), idPos, stalePos, stalePos, seenPos)
	return query, args
}

// RepairUnsettledIfStale 以单条 CAS 补写终态；false 表示谓词未命中（已终态、已续租或不存在）。
func RepairUnsettledIfStale(
	ctx context.Context,
	pool *Pool,
	id int64,
	patch DetailsPatch,
	staleAfter time.Duration,
	seenUpdatedAt time.Time,
) (bool, error) {
	query, args := BuildRepairUnsettledQuery(id, patch, staleAfter, seenUpdatedAt)
	var returnedID int64
	err := pool.QueryRow(ctx, query, args...).Scan(&returnedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: 补写未终态行失败: %w", err)
	}
	return true, nil
}

// ListUnsettledRequests 取双过期、游标之后的未终态行（有界）。
//
// 走 control 分道而不是 data/writer：本查询是后台巡检，既不该挤占热路径的读取预算，
// 更不该排在 writer 分道（预算为 1 条连接）上——那次排队会直接推迟在途请求的终态写入，
// 而巡检的本意恰恰是修补终态缺失。
func (p *Pools) ListUnsettledRequests(
	ctx context.Context,
	staleAfter time.Duration,
	after UnsettledCursor,
	limit int,
) ([]UnsettledRequest, error) {
	if limit <= 0 {
		return nil, errors.New("store: 未终态行查询必须有正的批量上限")
	}
	if staleAfter <= 0 {
		return nil, errors.New("store: 未终态行查询的阈值必须为正")
	}
	pool, err := p.Control()
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, listUnsettledRequestsQuery, staleAfter.Milliseconds(), after.CreatedAt, after.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: 查询未终态行失败: %w", err)
	}
	defer rows.Close()

	// 只三列且列集固定，直接用 pgx 扫描而不经 row_to_json：本查询不消费可变的列集。
	results := make([]UnsettledRequest, 0, limit)
	for rows.Next() {
		var item UnsettledRequest
		if err := rows.Scan(&item.ID, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: 读取未终态行失败: %w", err)
		}
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 遍历未终态行失败: %w", err)
	}
	return results, nil
}

// CostGapReason 是成本缺口行的**可证事实**分类。
//
// 缺口行的 cost_usd 为空（或只有输家成本）是同一个观测，成因却完全不同；不分开就只能
// 看到一条不分青红皂白的计数，真正的少账会被设计性空值淹掉。分类只用行内事实与价格表
// 的存在性，不读运行时设置、更不按近似价重算金额。
type CostGapReason string

const (
	// CostGapNonBillable：非 2xx 且没有任何用量。计费闸门对非成功请求要求「开关打开 +
	// 正向用量」，没有用量时无论开关如何都不可能计费。
	CostGapNonBillable CostGapReason = "non_billable"
	// CostGapNoUsage：2xx 但没有用量（上游未回报），成本解析在设计上就返回空。
	CostGapNoUsage CostGapReason = "no_usage"
	// CostGapPendingPrice：2xx、有用量，但价格表里两个候选模型名都没有可用价格。
	CostGapPendingPrice CostGapReason = "pending_price"
	// 当前存在价格不等于当时可以计价，不能据此断言历史写入失败。
	CostGapWriteFailed CostGapReason = "suspected_write_failure"
	// CostGapUnknown：非 2xx 但有用量——是否计费取决于 bill_non_successful_requests，
	// 行内没有这个事实，不猜。
	CostGapUnknown CostGapReason = "unknown"
)

// CostGapRequest 是一行「终态已提交、成本却未落库」的 message_request。
//
// 两种形态：cost_usd 为空（经典缺口），或 cost_usd 非空而 cost_breakdown 为空——
// 后者是「只有 hedge 输家的成本落过库」：AddHedgeLoserCost 只加 cost_usd，winner 成本
// 才写 cost_breakdown。只看 cost_usd IS NULL 会把这类少账整个漏掉。
type CostGapRequest struct {
	ID        int64
	CreatedAt time.Time
	Reason    CostGapReason
	// OnlyLosers 为真表示本行属于「只有输家成本已写」的形态。
	OnlyLosers bool
}

// listCostGapRequestsQuery 与 listUnsettledRequestsQuery 同形：行值游标、无 OFFSET，
// 区别是谓词取反（终态已提交、成本仍空）并多了事实分类。
//
// 谓词必须叠加 BillingCondition：cost_usd 为空的行里有一批是**设计上**就不该有成本的，
// 它们不是缺口，每轮报出来只会把真缺口淹掉。已知三类：
//   - 被拦截行（blocked_by 非空）：warmup 显式不写成本（见 guard 的 RecordWarmup：
//     「成本 NULL（显式不写，避免前端显示 $0）」），敏感词等拦截行写 0 而非 NULL；
//   - 回放审计行（is_replay）：成本归零、不经计费（见 drizzle/0116 的重放归一化）；
//   - 不计费端点（count_tokens / responses/compact）：见 store.NonBillingEndpoints
//     的注释——「这两类端点会写 message_request，但不得进入可计费口径」，
//     它们的响应不带 usage，结算本就不计费。
//
// 复用 BillingCondition 而不是就地另抄一份排除清单：可计费口径只能有一个真源，
// 否则账本与巡检会各自漂移。
//
// 「只有输家已写」的行只在 winner 成本本应存在时才纳入（2xx + 有用量 + 有价格）；
// 否则那笔输家成本是唯一应计的成本，不是缺口。
const listCostGapRequestsQuery = `
SELECT c.id, c.created_at, c.only_losers,
       CASE
         WHEN NOT c.succeeded AND NOT c.has_usage THEN 'non_billable'
         WHEN c.succeeded AND NOT c.has_usage THEN 'no_usage'
         WHEN c.succeeded AND c.has_usage AND c.has_price THEN 'suspected_write_failure'
         WHEN c.succeeded AND c.has_usage THEN 'pending_price'
         ELSE 'unknown'
       END AS reason
FROM (
  SELECT mr.id, mr.created_at,
         mr.cost_usd IS NULL AS cost_missing,
         (mr.cost_usd IS NOT NULL AND mr.cost_breakdown IS NULL
          AND mr.hedge_losers -> 0 IS NOT NULL) AS only_losers,
         mr.status_code BETWEEN 200 AND 299 AS succeeded,
         GREATEST(mr.input_tokens, mr.output_tokens, mr.cache_creation_input_tokens,
                  mr.cache_read_input_tokens, mr.cache_creation_5m_input_tokens,
                  mr.cache_creation_1h_input_tokens, 0) > 0 AS has_usage,
         EXISTS (
           SELECT 1 FROM model_prices p
           WHERE p.model_name IN (mr.model, mr.original_model)
             AND jsonb_typeof(p.price_data) = 'object'
         ) AS has_price
  FROM message_request mr
  WHERE mr.status_code IS NOT NULL
    AND mr.deleted_at IS NULL
    AND (mr.cost_usd IS NULL OR (mr.cost_breakdown IS NULL AND mr.hedge_losers -> 0 IS NOT NULL))
    AND ` + BillingCondition + `
    AND mr.created_at < $1
    AND (mr.created_at, mr.id) > ($2, $3)
) AS c
WHERE c.cost_missing
   OR (c.only_losers AND c.succeeded AND c.has_usage AND c.has_price)
ORDER BY c.created_at ASC, c.id ASC
LIMIT $4`

// ListCostGapRequests 取 cutoff 之前、游标之后的成本缺口行（有界）。
// 走 control 分道，理由同 ListUnsettledRequests：后台巡检不挤占热路径与 writer 预算。
func (p *Pools) ListCostGapRequests(
	ctx context.Context,
	cutoff time.Time,
	after UnsettledCursor,
	limit int,
) ([]CostGapRequest, error) {
	if limit <= 0 {
		return nil, errors.New("store: 成本缺口行查询必须有正的批量上限")
	}
	pool, err := p.Control()
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, listCostGapRequestsQuery, cutoff, after.CreatedAt, after.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: 查询成本缺口行失败: %w", err)
	}
	defer rows.Close()

	results := make([]CostGapRequest, 0, limit)
	for rows.Next() {
		var item CostGapRequest
		var reason string
		if err := rows.Scan(&item.ID, &item.CreatedAt, &item.OnlyLosers, &reason); err != nil {
			return nil, fmt.Errorf("store: 读取成本缺口行失败: %w", err)
		}
		item.Reason = CostGapReason(reason)
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: 遍历成本缺口行失败: %w", err)
	}
	return results, nil
}
