package marketdata

import (
	"math"
	"sort"
	"time"
)

type TrackingErrorResult struct {
	MethodVersion   int       `json:"methodVersion"`
	Value           float64   `json:"value"`
	Count           int       `json:"count"`
	Through         time.Time `json:"through"`
	Basis           string    `json:"basis"`
	BenchmarkSymbol string    `json:"benchmarkSymbol"`
}

const (
	TrackingMethodVersion  = 6
	maxDailyTrackingDiff   = 0.10
	minTrackingCorrelation = 0.80
	minTrackingBeta        = 0.65
	maxTrackingBeta        = 1.35
)

func trackingWindow(points []SeriesPoint, now time.Time) []SeriesPoint {
	from := now.AddDate(-1, 0, -30)
	window := make([]SeriesPoint, 0, len(points))
	for _, point := range points {
		if point.Date.IsZero() || !point.Date.Before(from) {
			window = append(window, point)
		}
	}
	return window
}

// Return observations must cover the same start AND end date. Comparing a
// multi-day fund return to a one-day benchmark return creates false tracking error.
type returnInterval struct{ From, To time.Time }

type matchedReturn struct {
	Interval returnInterval
	Fund     float64
	Base     float64
}

func validSeries(points []SeriesPoint, now time.Time) bool {
	seen := map[time.Time]bool{}
	for _, point := range points {
		if point.Date.IsZero() || point.Date.After(now) || seen[point.Date] || point.Value <= 0 || math.IsNaN(point.Value) || math.IsInf(point.Value, 0) {
			return false
		}
		seen[point.Date] = true
	}
	return true
}

func AnnualizedTrackingError(fund []SeriesPoint, fundBasis string, benchmark []SeriesPoint, benchmarkBasis string, now time.Time) (float64, int, time.Time, string) {
	strict := fundBasis == "adjusted_nav" && benchmarkBasis == "total_return"
	proxy := (fundBasis == "adjusted_nav_proxy" || fundBasis == "cumulative_nav_proxy") && benchmarkBasis == "adjusted_close_cny_proxy"
	if !strict && !proxy {
		return 0, 0, time.Time{}, "收益口径不兼容"
	}
	fund, benchmark = trackingWindow(fund, now), trackingWindow(benchmark, now)
	if !validSeries(fund, now) || !validSeries(benchmark, now) {
		return 0, 0, time.Time{}, "收益序列包含无效数值、重复或未来日期"
	}
	fundReturns := seriesReturns(fund, now.AddDate(-1, 0, 0))
	baseReturns := seriesReturns(benchmark, now.AddDate(-1, 0, 0))
	matched := make([]matchedReturn, 0, len(fundReturns))
	var through time.Time
	for interval, fundReturn := range fundReturns {
		if baseReturn, ok := baseReturns[interval]; ok {
			matched = append(matched, matchedReturn{Interval: interval, Fund: fundReturn, Base: baseReturn})
			if interval.To.After(through) {
				through = interval.To
			}
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Interval.To.Equal(matched[j].Interval.To) {
			return matched[i].Interval.From.Before(matched[j].Interval.From)
		}
		return matched[i].Interval.To.Before(matched[j].Interval.To)
	})
	return annualizeMatchedReturns(matched, through, now)
}

func annualizeMatchedReturns(matched []matchedReturn, through, now time.Time) (float64, int, time.Time, string) {
	if len(matched) < 120 {
		return 0, len(matched), through, "共同观测日不足 120 个"
	}
	if now.Sub(through) > 14*24*time.Hour {
		return 0, len(matched), through, "数据已陈旧"
	}
	fundVals := make([]float64, len(matched))
	baseVals := make([]float64, len(matched))
	diffs := make([]float64, len(matched))
	mean := 0.0
	for i, item := range matched {
		if math.IsNaN(item.Fund) || math.IsInf(item.Fund, 0) || math.IsNaN(item.Base) || math.IsInf(item.Base, 0) {
			return 0, len(matched), through, "收益序列包含无效数值"
		}
		diff := item.Fund - item.Base
		if math.IsNaN(diff) || math.IsInf(diff, 0) {
			return 0, len(matched), through, "收益序列包含无效数值"
		}
		if math.Abs(diff) > maxDailyTrackingDiff {
			return 0, len(matched), through, "收益序列存在单日异常跳变"
		}
		fundVals[i] = item.Fund
		baseVals[i] = item.Base
		diffs[i] = diff
		mean += diff
	}
	if corr, beta, ok := correlationAndBeta(fundVals, baseVals); ok {
		if corr < minTrackingCorrelation {
			lagForward, _, okForward := correlationAndBeta(fundVals[1:], baseVals[:len(baseVals)-1])
			lagBackward, _, okBackward := correlationAndBeta(fundVals[:len(fundVals)-1], baseVals[1:])
			if (okForward && lagForward >= minTrackingCorrelation) || (okBackward && lagBackward >= minTrackingCorrelation) {
				return 0, len(matched), through, "基金净值与基准日期存在错位"
			}
			return 0, len(matched), through, "基金净值与基准收益相关性异常"
		}
		if beta < minTrackingBeta || beta > maxTrackingBeta {
			return 0, len(matched), through, "基金净值与基准波动比例异常"
		}
	}
	mean /= float64(len(diffs))
	sum := 0.0
	for _, value := range diffs {
		difference := value - mean
		sum += difference * difference
	}
	value := math.Sqrt(sum/float64(len(diffs)-1)) * math.Sqrt(252)
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return 0, len(diffs), through, "收益数值超出有效范围"
	}
	return value, len(diffs), through, ""
}

func correlationAndBeta(xs, ys []float64) (float64, float64, bool) {
	if len(xs) != len(ys) || len(xs) < 2 {
		return 0, 0, false
	}
	meanX, meanY := 0.0, 0.0
	for i := range xs {
		meanX += xs[i]
		meanY += ys[i]
	}
	meanX /= float64(len(xs))
	meanY /= float64(len(ys))
	var cov, varX, varY float64
	for i := range xs {
		dx := xs[i] - meanX
		dy := ys[i] - meanY
		cov += dx * dy
		varX += dx * dx
		varY += dy * dy
	}
	stdX := math.Sqrt(varX / float64(len(xs)-1))
	stdY := math.Sqrt(varY / float64(len(ys)-1))
	if stdX <= 1e-6 || stdY <= 1e-6 {
		return 0, 0, false
	}
	denom := math.Sqrt(varX * varY)
	if denom <= 0 || math.IsNaN(denom) || math.IsInf(denom, 0) || varY <= 0 {
		return 0, 0, false
	}
	return cov / denom, cov / varY, true
}

func seriesReturns(points []SeriesPoint, from time.Time) map[returnInterval]float64 {
	points = append([]SeriesPoint(nil), points...)
	sort.Slice(points, func(i, j int) bool { return points[i].Date.Before(points[j].Date) })
	out := map[returnInterval]float64{}
	for i := 1; i < len(points); i++ {
		if points[i].Date.Before(from) || points[i-1].Value <= 0 {
			continue
		}
		out[returnInterval{points[i-1].Date, points[i].Date}] = points[i].Value/points[i-1].Value - 1
	}
	return out
}
