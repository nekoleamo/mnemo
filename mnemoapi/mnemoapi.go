// Package mnemoapi 是 mnemo 引擎的**薄封装**(给宿主内嵌用,不是新一层抽象)。
//
// 为什么要有它:gah 要把记忆检索**内嵌**进自己的二进制(每条会话检索不再起外部进程、
// 不再扫 jsonl),但 mnemo 的实现全在 internal/ —— 外部模块 import 不了。做法有两个:
// ① 把 internal 全部改成 public(等于放弃边界);② 只开一个薄门面,把"宿主真正要用的
// 那几条路径"转发出去。这里选 ②:门面只有 12 个包的**闭包**(store/retrieve/rank/vecmath/
// vector/project/tier + docs/domain/entity/payload/redact),不抬 llm/deep/reflect/digest/
// ranker/work/expose/capture/maint/titlefit/modelcfg/detect —— 那些带模型调用与后台维护,
// 内嵌方用不上,抬进来只会把二进制撑大(实测过:整包闭包比这个子集多 ~2 MiB)。
//
// 纪律:
//   - 门面里**不写业务逻辑**:只有类型别名与一次性转发。任何"顺手加个便利方法"都意味着
//     两处实现,迟早在两个宿主之间漂移;
//   - 类型全部是别名(=),不是新结构体:宿主拿到的 Hit/EventRow 就是引擎自己的类型,
//     不需要在边界上转换一遍(转换层是 bug 的温床:字段漏拷不会报错)。
package mnemoapi

import (
	"context"

	"github.com/nekoleamo/mnemo/internal/store"
	"github.com/nekoleamo/mnemo/internal/tier"

	"github.com/nekoleamo/mnemo/internal/retrieve"

	// 闭包里其余包:通过上面的 store/retrieve 的传递依赖已经链进来;这里显式引用是为了
	// 让"哪 12 个包属于内嵌闭包"在代码里可见(而不是靠链接器的巧合)。
	_ "github.com/nekoleamo/mnemo/internal/docs"
	_ "github.com/nekoleamo/mnemo/internal/domain"
	_ "github.com/nekoleamo/mnemo/internal/entity"
	_ "github.com/nekoleamo/mnemo/internal/payload"
	_ "github.com/nekoleamo/mnemo/internal/project"
	_ "github.com/nekoleamo/mnemo/internal/rank"
	_ "github.com/nekoleamo/mnemo/internal/redact"
	_ "github.com/nekoleamo/mnemo/internal/vecmath"
	_ "github.com/nekoleamo/mnemo/internal/vector"
)

// —— 类型别名(与引擎完全同型)——

// DB 数据库句柄(只读或读写)。
type DB = store.DB

// EventRow 一条待写入的事件(会话内的一条消息/工具结果)。
type EventRow = store.EventRow

// SessionRow 一条会话的元信息。
type SessionRow = store.SessionRow

// Source 采集来源(内嵌方一般只用一条:自己的会话日志)。
type Source = store.Source

// Hit 一条召回结果。
type Hit = retrieve.Hit

// Stats 本次召回的统计(延迟/候选数/字节数)。
type Stats = retrieve.Stats

// Options 召回参数(默认 DefaultOptions:Limit=8、Snippet=480)。
type Options = retrieve.Options

// Recaller 召回器(持有读连接,可并发复用)。
type Recaller = retrieve.Recaller

// Tier 档位(base/pro/…):内嵌方恒用 base(零模型)。
type Tier = tier.Tier

// —— 一次性转发 ——

// Open 打开(或新建)数据库(读写)。
func Open(path string) (*DB, error) { return store.Open(path) }

// OpenRead 只读打开(宿主的检索路径用它,免得写入侧被误触)。
func OpenRead(path string) (*DB, error) { return store.OpenRead(path) }

// NewRecaller 构造召回器。
func NewRecaller(db *DB) *Recaller { return retrieve.New(db) }

// DefaultOptions 默认召回参数。
func DefaultOptions() Options { return retrieve.DefaultOptions() }

// ParseTier 解析档位字符串。
func ParseTier(s string) (Tier, error) { return tier.Parse(s) }

// NowMS 当前毫秒时间戳(写入事件的 TS 用它,与引擎同源)。
func NowMS() int64 { return store.NowMS() }

// Recall 一次召回(转发,不改语义;ctx 取消会中断查询)。
func Recall(ctx context.Context, r *Recaller, query string, opt Options) ([]Hit, Stats, error) {
	return r.Recall(ctx, query, opt)
}

// SlimIndex 关掉 events_trgm(子串路)并只留 events_fts + events_cjk(幂等)。
//
// 内嵌方(gah)用它把索引裁到"中文 bigram + 英文词法"两套:实测全库里 events_trgm
// 占 234 MiB / 19.2%,而 gah 的检索目标(找会话)由 cjk 覆盖。用户自己的库不走这条。
//
// 两件宿主需要知道的事:
//   - **顺序: Open → SlimIndex → NewRecaller。** 子串路要不要发是 NewRecaller 探一次表后
//     缓存在 Recaller 上的：先建 Recaller 再瘦身，那个句柄会整个生命周期带着"表在"的
//     判定发必败查询（不报错）。已经建了就重建一个。
//   - 不用再设 MNEMO_LANE_TRGM=0：缺 events_trgm 时子串路自动关
//     （以前每次召回会发 2~6 条必败查询，错在 alive>0 时被丢弃）；
//   - DROP 不会让文件变小，要真吐回磁盘得自己跑一次 VACUUM（整库重写 + 两倍盘）。
func SlimIndex(db *DB) error { return db.SlimIndex() }

// HasTrgm 报告 events_trgm 是否还在(契约测试用:内嵌库必须为 false)。
//
// 带 error:句柄坏了也返回 false 的话,「必须为 false」就成了空转的断言。
func HasTrgm(db *DB) (bool, error) { return db.HasTrgm() }

// Bigrams 中文 bigram 预切(与引擎写入 notes/pages 时**同一份实现**)。
//
// 为什么必须走这里而不是宿主自己写一份:它是 notes_cjk/pages 的 external content 列,
// 宿主自己切的形状与引擎不一致时,那条记录**永远搜不到**,而且不报错 —— 是那种
// "功能看着在、就是查不出来"的静默失效。
func Bigrams(s string) string { return store.Bigrams(s) }

// NoteBigram 笔记的 bigram 列(引擎 AddNote 用的就是它:Normalize 之后再切 bigram)。
//
// 宿主写 notes 时必须用它,而不是裸 Bigrams:少了 Normalize 那一步,形状就对不上。
func NoteBigram(s string) string { return store.NoteBigram(s) }
