package model

// Service 是「模型建议」的对外入口：把生成器与仓储装配在一起。
//
// 与 rca.Service 的分工：那个包负责**跑调查**（带工具集的多轮对话），
// 这里负责**出建议**（一次问答 → 落成 pending 建议）。分开是因为两者的
// 失败模式与成本完全不同 —— 调查跑几分钟、建议跑十几秒，
// 建议失败不该影响调查的排队，反之亦然。
//
// 模型服务不可用时（gen == nil）整个 Service 降级为"不能生成"，但
// **列表与采纳仍然可用** —— 已经生成的建议还等着人看。这与
// rca 包"模型是增强项、不是入口依赖"的纪律一致。

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct {
	store *Store
	eval  *EvalStore
	gen   Generator
}

func New(pool *pgxpool.Pool, gen Generator) *Service {
	return &Service{
		store: NewStore(pool),
		eval:  NewEvalStore(pool),
		gen:   gen,
	}
}

// SuggestionStore 建议仓储（接口层读列表 / 采纳）。
func (s *Service) SuggestionStore() *Store { return s.store }

// EvalStore 评估集仓储。
func (s *Service) EvalStore() *EvalStore { return s.eval }

// CanGenerate 模型服务是否可用。
//
// 与 rca.Service.Enabled() 同口径：URL 为空表示关闭。
// 接口层按它决定"生成"按钮是否可点 —— 不可点时按钮置灰并说明原因，
// 而不是点了报 503（那会让人以为服务坏了）。
func (s *Service) CanGenerate() bool { return s != nil && s.gen != nil }

// GenTimeout 生成建议的单次上限。
//
// 比 rca 的调查上限（180s）短得多：建议是"一次性问答"，没有多轮工具调用，
// 十几秒不出结果就是模型服务有问题。等 180s 只会让页面转三分钟。
const GenTimeout = 30 * time.Second

// withTimeout 生成建议统一走的超时包装。
//
// 抽出来是因为三类生成器都要它 —— 各写一遍会有"某一路忘了设超时"，
// 表现是那一类生成把请求挂到网关超时，而另外两类正常。
func (s *Service) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, GenTimeout)
}
