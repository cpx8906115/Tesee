package unlock

import "fmt"

// GateConfig mirrors the Tesee settings that control unlocking.
//
// Semantics (do not "fix" the zeros):
//   - AutoUnlock off, DailyMax == 0, or PerRunMax == 0 pauses ALL
//     unlocking, manual included. 0 is paused, never unlimited.
//   - HDHavenDirectMaxPoints (default 0) caps a single unlock on
//     EVERY path (direct link and subscription alike; 聚影 has no
//     setting and is free-only): price <= cap
//     auto-unlocks, price > cap needs explicit confirmation.
//     0 therefore means free-only. (2026-12-18 audit P1-1: the
//     subscription path used to skip this cap, so a 20/30-point
//     candidate auto-spent whenever MaxPointsPerItem was 0.)
//   - MaxPointsPerItem (subscription path) is an additional cap on
//     top of the per-source cap; there 0 means no per-item cap.
type GateConfig struct {
	AutoUnlock             bool
	DailyMax               int // unlock_daily_max
	PerRunMax              int // unlock_max_per_run
	HDHavenDirectMaxPoints int // hdhaven_direct_max_points
	MaxPointsPerItem       int // unlock_max_points_per_item (0 = no extra cap)
	MinBalanceReserve      int // unlock_min_balance_reserve
}

// DefaultGateConfig returns the production defaults: auto-unlock
// off and daily max 0 (i.e. paused until explicitly opened),
// per-run 1 (2026-12-26 caliber; settingsapi.Defaults mirrors
// it for the UI), direct caps 0 (free-only).
func DefaultGateConfig() GateConfig {
	return GateConfig{AutoUnlock: false, DailyMax: 0, PerRunMax: 1}
}

// Usage is the current consumption against the gate budgets.
type Usage struct {
	Today   int // paid unlocks done today (pending+unlocked rows, points>0)
	ThisRun int // unlocks already done in this run
}

// Decision is the pure gate verdict.
type Decision struct {
	Allowed bool
	// Paused distinguishes "gate closed by configuration" (auto off /
	// a max is 0) from "budget exhausted for now" (deferred).
	Paused bool
	Reason string
}

// EvaluateGate is the pure gate判定. Manual unlocks are subject to
// the same gate as automatic ones, with one difference inherited
// from Tesee: the per-run *count* budget only throttles automatic
// runs; a manual unlock still respects the daily count and the
// paused configuration.
func EvaluateGate(cfg GateConfig, usage Usage, manual bool) Decision {
	// Unknown price counts as paid (conservative legacy verdict).
	return EvaluateGateForPrice(cfg, usage, manual, 1)
}

// EvaluateGateForPrice is EvaluateGate for a candidate of known
// price: a zero-point unlock does not consume the daily budget
// (2026-12-17 用户: 0 分解锁不占每日名额), so an exhausted
// daily budget does not block it. The paused configuration
// (auto off / a max == 0) and the per-run budget still apply.
func EvaluateGateForPrice(cfg GateConfig, usage Usage, manual bool, price int) Decision {
	if !cfg.AutoUnlock {
		return Decision{Paused: true, Reason: "自动解锁已关闭"}
	}
	if cfg.PerRunMax <= 0 {
		return Decision{Paused: true, Reason: "单轮解锁上限为 0"}
	}
	if cfg.DailyMax <= 0 {
		return Decision{Paused: true, Reason: "每日解锁上限为 0"}
	}
	if !manual && usage.ThisRun >= cfg.PerRunMax {
		return Decision{Reason: "本轮解锁预算已满"}
	}
	if price > 0 && usage.Today >= cfg.DailyMax {
		return Decision{Reason: fmt.Sprintf("今日解锁预算已达上限（%d）", cfg.DailyMax)}
	}
	return Decision{Allowed: true}
}

// DirectMaxPoints returns the direct-unlock points cap for a source.
// Sources without a direct cap setting (聚影) return 0 = free-only,
// matching the conservative default.
func (cfg GateConfig) DirectMaxPoints(source string) int {
	switch source {
	case SourceHDHaven:
		return max0(cfg.HDHavenDirectMaxPoints)
	default:
		return 0
	}
}

// PointsDecision is the pure points-cap verdict for one candidate.
type PointsDecision struct {
	Allowed      bool
	NeedsConfirm bool // direct path: price above cap, ask the user
	Reason       string
	// MaxPoints is the cap to pass upstream as max_points when allowed
	// (direct path: max(price, cap) once confirmed, as in Tesee).
	MaxPoints int
}

// CheckDirectPoints applies the direct-unlock cap: price <= cap
// auto-unlocks (cap 0 = only free), price > cap needs confirmation;
// a confirmed unlock may spend the full price.
func CheckDirectPoints(price, cap int, confirmed bool) PointsDecision {
	cap = max0(cap)
	price = max0(price)
	if price > cap && !confirmed {
		return PointsDecision{
			NeedsConfirm: true,
			Reason:       fmt.Sprintf("解锁需 %d 积分（自动上限 %d）", price, cap),
			MaxPoints:    cap,
		}
	}
	return PointsDecision{Allowed: true, MaxPoints: max(price, cap)}
}

// CheckItemPoints applies the subscription per-item cap, where
// maxPerItem == 0 means unlimited (unlike the gate maxes).
func CheckItemPoints(price, maxPerItem int) PointsDecision {
	if maxPerItem > 0 && price > maxPerItem {
		return PointsDecision{
			Reason:    fmt.Sprintf("积分超单条上限（需 %d，上限 %d）", price, maxPerItem),
			MaxPoints: maxPerItem,
		}
	}
	return PointsDecision{Allowed: true, MaxPoints: max0(price)}
}

// CheckBalanceReserve verifies spending price keeps at least reserve
// points. Unknown balance (nil) does not block, as in Tesee.
func CheckBalanceReserve(balance *int, price, reserve int) PointsDecision {
	if balance != nil && *balance-price < reserve {
		return PointsDecision{
			Reason: fmt.Sprintf("积分不足（需 %d，当前 %d，保留 %d）", price, *balance, reserve),
		}
	}
	return PointsDecision{Allowed: true, MaxPoints: max0(price)}
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
