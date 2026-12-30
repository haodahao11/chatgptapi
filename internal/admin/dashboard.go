package admin

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

type dashboardMetrics struct {
	Status         string  `json:"status"`
	Ready          bool    `json:"ready"`
	Stale          bool    `json:"stale"`
	Source         string  `json:"source"`
	SourceRevision *string `json:"source_revision"`
	LastIngestedAt *string `json:"last_ingested_at"`
	FreshnessMS    *int64  `json:"freshness_ms"`
	CheckpointAt   *string `json:"checkpoint_at"`
	FailureReason  *string `json:"failure_reason"`
	RetentionDays  int     `json:"retention_days"`
}

type dashboardRuntime struct {
	RuntimeMode          string   `json:"runtime_mode"`
	InstanceName         string   `json:"instance_name"`
	Distribution         string   `json:"distribution"`
	KernelVersion        string   `json:"kernel_version"`
	Architecture         string   `json:"architecture"`
	PythonVersion        string   `json:"python_version"`
	CPUCapacity          float64  `json:"cpu_capacity"`
	ServiceStartedAt     string   `json:"service_started_at"`
	ServiceUptimeSeconds int64    `json:"service_uptime_seconds"`
	ProcessCPUPercent    *float64 `json:"process_cpu_percent"`
	ProcessMemoryBytes   *int64   `json:"process_memory_bytes"`
	ProcessMemoryPercent *float64 `json:"process_memory_percent"`
	MemoryScope          string   `json:"memory_scope"`
	MemoryPercent        *float64 `json:"memory_percent"`
	StoragePercent       *float64 `json:"storage_percent"`
	NetworkRxBytesPerSec *float64 `json:"network_rx_bytes_per_sec"`
	NetworkTxBytesPerSec *float64 `json:"network_tx_bytes_per_sec"`
	HeapAllocBytes       *int64   `json:"heap_alloc_bytes"`
	HeapInuseBytes       *int64   `json:"heap_inuse_bytes"`
	HeapIdleBytes        *int64   `json:"heap_idle_bytes"`
	HeapReleasedBytes    *int64   `json:"heap_released_bytes"`
	HeapSysBytes         *int64   `json:"heap_sys_bytes"`
	NumGoroutine         int      `json:"num_goroutine"`
	NumGC                uint32   `json:"num_gc"`
}

type dashboardBucket struct {
	Label                string   `json:"label"`
	StartAt              string   `json:"start_at"`
	EndAt                string   `json:"end_at"`
	TotalCalls           int      `json:"total_calls"`
	SuccessCalls         int      `json:"success_calls"`
	FinalFailedCalls     int      `json:"final_failed_calls"`
	SuccessRate          *float64 `json:"success_rate"`
	AvgSuccessDurationMS *float64 `json:"avg_success_duration_ms"`
	SwitchCount          int      `json:"switch_count"`
	SwitchRecovered      int      `json:"switch_recovered"`
	SwitchRecoveryRate   *float64 `json:"switch_recovery_rate"`
}

type dashboardRange struct {
	TimeRange string `json:"time_range"`
	Window    struct {
		Requested   string `json:"requested"`
		StartAt     string `json:"start_at"`
		EndAt       string `json:"end_at"`
		BucketUnit  string `json:"bucket_unit"`
		BucketCount int    `json:"bucket_count"`
	} `json:"window"`
	Totals struct {
		Total                int      `json:"total"`
		Success              int      `json:"success"`
		FinalFailed          int      `json:"final_failed"`
		SuccessRate          *float64 `json:"success_rate"`
		AvgSuccessDurationMS *float64 `json:"avg_success_duration_ms"`
	} `json:"totals"`
	Switching struct {
		Requests     int      `json:"requests"`
		Count        int      `json:"count"`
		Recovered    int      `json:"recovered"`
		RecoveryRate *float64 `json:"recovery_rate"`
	} `json:"switching"`
	Buckets []dashboardBucket `json:"buckets"`
	Trend   struct {
		Labels                  []string              `json:"labels"`
		SuccessRequests         []int                 `json:"success_requests"`
		FinalFailedRequests     []int                 `json:"final_failed_requests"`
		SuccessRate             []*float64            `json:"success_rate"`
		SwitchCount             []int                 `json:"switch_count"`
		ModelSuccessRequests    map[string][]int      `json:"model_success_requests"`
		ModelAvgSuccessDuration map[string][]*float64 `json:"model_avg_success_duration_ms"`
	} `json:"trend"`
}

func (s *Store) dashboardAccountStats() (dashboardAccountCounts, int64, int64, int64, int, int, map[string]int, error) {
	var counts dashboardAccountCounts
	var legacyTotal, legacyDisabled int
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN enabled=0 THEN 1 ELSE 0 END),0) FROM accounts`).Scan(&legacyTotal, &legacyDisabled); err != nil {
		return counts, 0, 0, 0, 0, 0, nil, err
	}
	counts.total, counts.disabled = legacyTotal, legacyDisabled
	var totalQuota, totalSuccess, totalFail int64
	var unknownQuota, unlimitedQuota int
	byType := make(map[string]int)
	err := s.ForEachUpstreamAccount(context.Background(), func(account UpstreamAccount) error {
		counts.total++
		switch accountDashboardStatusCategory(account) {
		case "limited":
			counts.limited++
		case "abnormal":
			counts.abnormal++
		case "disabled":
			counts.disabled++
		}
		plan := accountText(account.Data, "type")
		if plan == "" {
			plan = "unknown"
		}
		byType[plan]++
		totalSuccess += accountInt(account.Data, "success", 0)
		totalFail += accountInt(account.Data, "fail", 0)
		if accountText(account.Data, "status") == "正常" {
			if accountBool(account.Data, "image_quota_unknown", true) {
				if normalized := normalizeAccountType(accountText(account.Data, "type")); normalized == "Pro" || normalized == "ProLite" {
					unlimitedQuota++
				} else {
					unknownQuota++
				}
			} else {
				totalQuota += max(int64(0), accountInt(account.Data, "quota", 0))
			}
		}
		return nil
	})
	if err != nil {
		return counts, 0, 0, 0, 0, 0, nil, err
	}
	counts.active = counts.total - counts.disabled - counts.limited - counts.abnormal
	if counts.active < 0 {
		counts.active = 0
	}
	return counts, totalQuota, totalSuccess, totalFail, unknownQuota, unlimitedQuota, byType, nil
}

func (h *Handler) dashboard() (map[string]any, error) {
	accountCounts, totalQuota, totalSuccess, totalFail, unknownQuota, unlimitedQuota, byType, err := h.store.dashboardAccountStats()
	if err != nil {
		return nil, err
	}
	ranges, _, _, _, err := h.dashboardCallMetrics()
	if err != nil {
		return nil, err
	}
	accountHealthy := accountCounts.active > 0 || unlimitedQuota > 0
	effective, _, _, err := h.store.settingsSnapshot()
	if err != nil {
		return nil, err
	}
	imageSettings, _ := effective["image_storage"].(map[string]any)
	imageTaskActive, imageTaskQueued := h.imageTaskRuntimeSnapshot()
	imageResponseActive, imageResponseQueued := h.store.ImageResponseProcessingSnapshot()
	// Go 版直接从 SQLite 聚合当前 call_records，没有 Python 版的异步指标快照。
	// 因此只要聚合查询成功，即使当前调用数为 0，也代表数据已成功读取，不能误报为 stale。
	metricsReady := true
	status := "degraded"
	if metricsReady {
		status = "ready"
	}
	overallStatus := "degraded"
	if metricsReady && accountHealthy {
		overallStatus = "ok"
	}
	return map[string]any{
		"status":     overallStatus,
		"healthy":    metricsReady && accountHealthy,
		"version":    appVersion,
		"meta":       map[string]any{"schema_version": 5, "generated_at": time.Now().In(beijingTime).Format(time.RFC3339), "available_ranges": []string{"24h", "7d", "30d"}},
		"metrics":    dashboardMetrics{Status: status, Ready: metricsReady, Stale: !metricsReady, Source: "go-sqlite-live", RetentionDays: 30},
		"runtime":    runtimeEnvironmentSnapshot(h.store.dataDirectory),
		"operations": map[string]int{"active_requests": len(h.store.ListActiveCalls()), "image_task_active": imageTaskActive, "image_task_queued": imageTaskQueued, "image_response_active": imageResponseActive, "image_response_queued": imageResponseQueued},
		"accounts":   map[string]any{"total": accountCounts.total, "cumulative_total": accountCounts.total, "active": accountCounts.active, "limited": accountCounts.limited, "abnormal": accountCounts.abnormal, "disabled": accountCounts.disabled, "total_quota": totalQuota, "unlimited_quota_count": unlimitedQuota, "unknown_quota_count": unknownQuota, "total_success": totalSuccess, "total_fail": totalFail, "by_type": byType, "healthy": accountHealthy},
		// 与 Python 概览一致：只投影配置，不在概览轮询时检查图片存储或扫描图片目录。
		"storage": map[string]any{"application_database": map[string]any{"backend": "sqlite", "status": "ready"}, "image_storage": map[string]any{"enabled": imageSettings["enabled"], "mode": imageSettings["mode"], "status": "not_checked", "available": nil, "image_count": nil, "image_size_bytes": nil}},
		"ranges":  ranges,
	}, nil
}

func (h *Handler) dashboardCallMetrics() (map[string]dashboardRange, int, int, int, error) {
	h.dashboardMetricsMu.Lock()
	defer h.dashboardMetricsMu.Unlock()
	if h.dashboardRanges != nil && time.Since(h.dashboardMetricsAt) < 10*time.Second {
		return h.dashboardRanges, h.dashboardTotals[0], h.dashboardTotals[1], h.dashboardTotals[2], nil
	}
	nowBeijing := time.Now().In(beijingTime)
	windowEnd := time.Date(nowBeijing.Year(), nowBeijing.Month(), nowBeijing.Day()+1, 0, 0, 0, 0, beijingTime)
	ranges, total, success, failed, err := h.store.dashboardCallAggregates(windowEnd.AddDate(0, 0, -30))
	if err != nil {
		return nil, 0, 0, 0, err
	}
	h.dashboardRanges = ranges
	h.dashboardTotals = [3]int{total, success, failed}
	h.dashboardMetricsAt = time.Now()
	return ranges, total, success, failed, nil
}

func (s *Store) dashboardCallAggregates(since time.Time) (map[string]dashboardRange, int, int, int, error) {
	var total, success, failed int
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN outcome IN ('success','partial_success') THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN COALESCE(outcome,'') NOT IN ('success','partial_success','text_review','client_canceled','generated_but_delivery_failed') THEN 1 ELSE 0 END),0) FROM call_record_projection`).Scan(&total, &success, &failed); err != nil {
		return nil, 0, 0, 0, err
	}
	hourly := newDashboardRangeBuilder("24h", 24, "hour")
	daily := newDashboardRangeBuilder("7d", 7, "day")
	monthly := newDashboardRangeBuilder("30d", 30, "day")
	rows, err := s.db.Query(`SELECT created_at, CASE WHEN json_valid(data) THEN json_extract(data,'$.outcome') END, CASE WHEN json_valid(data) THEN json_extract(data,'$.model') END, CASE WHEN json_valid(data) THEN COALESCE(json_extract(data,'$.duration_ms'),0) ELSE 0 END, CASE WHEN json_valid(data) THEN COALESCE(json_extract(data,'$.switch_count'),0) ELSE 0 END, CASE WHEN json_valid(data) THEN COALESCE(json_extract(data,'$.attempt_count'),0) ELSE 0 END FROM call_records WHERE created_at>=? AND json_valid(data)=1 ORDER BY created_at`, beijingTimestamp(since))
	if err != nil {
		return nil, 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var createdAt, outcome, model sql.NullString
		var duration, switches, attempts sql.NullInt64
		if err := rows.Scan(&createdAt, &outcome, &model, &duration, &switches, &attempts); err != nil {
			return nil, 0, 0, 0, err
		}
		started, parseErr := time.Parse(time.RFC3339Nano, createdAt.String)
		if parseErr != nil {
			continue
		}
		normalizedOutcome := outcome.String
		if normalizedOutcome == "partial_success" {
			normalizedOutcome = "success"
		} else if normalizedOutcome == "text_review" || normalizedOutcome == "generated_but_delivery_failed" {
			normalizedOutcome = "excluded"
		}
		for _, builder := range []*dashboardRangeBuilder{hourly, daily, monthly} {
			builder.add(started, normalizedOutcome, model.String, duration.Int64, int(switches.Int64), int(attempts.Int64))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, 0, err
	}
	return map[string]dashboardRange{"24h": hourly.finish(), "7d": daily.finish(), "30d": monthly.finish()}, total, success, failed, nil
}

func emptyDashboardRange(name string, count int, unit string) dashboardRange {
	now := time.Now().In(beijingTime)
	end := now.Truncate(time.Hour).Add(time.Hour)
	start := end.Add(-time.Duration(count) * time.Hour)
	if unit == "day" {
		end = time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, beijingTime)
		start = end.AddDate(0, 0, -count)
	}
	result := dashboardRange{TimeRange: name, Buckets: make([]dashboardBucket, 0, count)}
	result.Window.Requested = name
	result.Window.StartAt = start.Format(time.RFC3339)
	result.Window.EndAt = end.Format(time.RFC3339)
	result.Window.BucketUnit = unit
	result.Window.BucketCount = count
	result.Trend.Labels = make([]string, 0, count)
	result.Trend.SuccessRequests = make([]int, 0, count)
	result.Trend.FinalFailedRequests = make([]int, 0, count)
	result.Trend.SuccessRate = make([]*float64, 0, count)
	result.Trend.SwitchCount = make([]int, 0, count)
	result.Trend.ModelSuccessRequests = map[string][]int{}
	result.Trend.ModelAvgSuccessDuration = map[string][]*float64{}
	for index := 0; index < count; index++ {
		bucketStart := start
		bucketEnd := start.Add(time.Hour)
		if unit == "day" {
			bucketEnd = start.AddDate(0, 0, 1)
		}
		label := bucketStart.Format("01-02 15:00")
		if unit == "day" {
			label = bucketStart.Format("01-02")
		}
		result.Buckets = append(result.Buckets, dashboardBucket{Label: label, StartAt: bucketStart.Format(time.RFC3339), EndAt: bucketEnd.Format(time.RFC3339)})
		result.Trend.Labels = append(result.Trend.Labels, label)
		result.Trend.SuccessRequests = append(result.Trend.SuccessRequests, 0)
		result.Trend.FinalFailedRequests = append(result.Trend.FinalFailedRequests, 0)
		result.Trend.SuccessRate = append(result.Trend.SuccessRate, nil)
		result.Trend.SwitchCount = append(result.Trend.SwitchCount, 0)
		start = bucketEnd
	}
	return result
}

func buildDashboardRange(name string, count int, unit string, records []map[string]any) dashboardRange {
	result := emptyDashboardRange(name, count, unit)
	indexByLabel := map[string]int{}
	for index, bucket := range result.Buckets {
		indexByLabel[bucket.Label] = index
	}
	modelSuccess := map[string][]int{}
	modelDurationSum := map[string][]float64{}
	modelDurationCount := map[string][]int{}
	bucketDurationSum := make([]int64, count)
	bucketDurationCount := make([]int, count)
	for _, record := range records {
		started, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(record["started_at"]))
		if started.IsZero() {
			continue
		}
		local := started.In(beijingTime)
		label := local.Format("01-02 15:00")
		if unit == "day" {
			label = local.Format("01-02")
		}
		index, ok := indexByLabel[label]
		if !ok {
			continue
		}
		bucket := &result.Buckets[index]
		bucket.TotalCalls++
		outcome := fmt.Sprint(record["outcome"])
		duration := int64(toInt(record["duration_ms"], 0))
		model := textValue(record["model"])
		if outcome == "success" {
			bucket.SuccessCalls++
			result.Totals.Success++
			bucketDurationSum[index] += duration
			bucketDurationCount[index]++
			if model != "" {
				if _, exists := modelSuccess[model]; !exists {
					modelSuccess[model] = make([]int, count)
					modelDurationSum[model] = make([]float64, count)
					modelDurationCount[model] = make([]int, count)
				}
				modelSuccess[model][index]++
				modelDurationSum[model][index] += float64(duration)
				modelDurationCount[model][index]++
			}
		} else if outcome != "excluded" && outcome != "client_canceled" && outcome != "generated_but_delivery_failed" {
			bucket.FinalFailedCalls++
			result.Totals.FinalFailed++
		}
		result.Totals.Total++
		switchCount := toInt(record["switch_count"], 0)
		if switchCount == 0 {
			if attempts := toInt(record["attempt_count"], 0); attempts > 1 {
				switchCount = attempts - 1
			}
		}
		if switchCount > 0 {
			bucket.SwitchCount += switchCount
			result.Switching.Count += switchCount
			result.Switching.Requests++
			if outcome == "success" {
				bucket.SwitchRecovered++
				result.Switching.Recovered++
			}
		}
		result.Trend.SuccessRequests[index] = bucket.SuccessCalls
		result.Trend.FinalFailedRequests[index] = bucket.FinalFailedCalls
	}
	if result.Totals.Total > 0 {
		measured := result.Totals.Success + result.Totals.FinalFailed
		if measured > 0 {
			rate := float64(result.Totals.Success) * 100 / float64(measured)
			result.Totals.SuccessRate = &rate
		}
	}
	for index := range result.Buckets {
		bucket := &result.Buckets[index]
		measured := bucket.SuccessCalls + bucket.FinalFailedCalls
		if measured > 0 {
			rate := float64(bucket.SuccessCalls) * 100 / float64(measured)
			bucket.SuccessRate = &rate
			result.Trend.SuccessRate[index] = &rate
		}
		if bucketDurationCount[index] > 0 {
			avg := float64(bucketDurationSum[index]) / float64(bucketDurationCount[index])
			bucket.AvgSuccessDurationMS = &avg
		}
		if bucket.SwitchCount > 0 {
			rate := float64(bucket.SwitchRecovered) * 100 / float64(bucket.SwitchCount)
			bucket.SwitchRecoveryRate = &rate
		}
	}
	if result.Switching.Count > 0 {
		rate := float64(result.Switching.Recovered) * 100 / float64(result.Switching.Count)
		result.Switching.RecoveryRate = &rate
	}
	totalDuration := int64(0)
	for _, sum := range bucketDurationSum {
		totalDuration += sum
	}
	if result.Totals.Success > 0 {
		avg := float64(totalDuration) / float64(result.Totals.Success)
		result.Totals.AvgSuccessDurationMS = &avg
	}
	for model, values := range modelSuccess {
		result.Trend.ModelSuccessRequests[model] = values
		averages := make([]*float64, count)
		for index := 0; index < count; index++ {
			if modelDurationCount[model][index] > 0 {
				avg := modelDurationSum[model][index] / float64(modelDurationCount[model][index])
				averages[index] = &avg
			}
		}
		result.Trend.ModelAvgSuccessDuration[model] = averages
	}
	return result
}

type dashboardRangeBuilder struct {
	result              dashboardRange
	indexByLabel        map[string]int
	modelSuccess        map[string][]int
	modelDurationSum    map[string][]float64
	modelDurationCount  map[string][]int
	bucketDurationSum   []int64
	bucketDurationCount []int
}

func newDashboardRangeBuilder(name string, count int, unit string) *dashboardRangeBuilder {
	result := emptyDashboardRange(name, count, unit)
	indexByLabel := make(map[string]int, len(result.Buckets))
	for index, bucket := range result.Buckets {
		indexByLabel[bucket.Label] = index
	}
	return &dashboardRangeBuilder{
		result: result, indexByLabel: indexByLabel,
		modelSuccess: map[string][]int{}, modelDurationSum: map[string][]float64{}, modelDurationCount: map[string][]int{},
		bucketDurationSum: make([]int64, count), bucketDurationCount: make([]int, count),
	}
}

func (b *dashboardRangeBuilder) add(started time.Time, outcome, model string, duration int64, switchCount, attemptCount int) {
	local := started.In(beijingTime)
	label := local.Format("01-02 15:00")
	if b.result.Window.BucketUnit == "day" {
		label = local.Format("01-02")
	}
	index, ok := b.indexByLabel[label]
	if !ok {
		return
	}
	bucket := &b.result.Buckets[index]
	bucket.TotalCalls++
	if outcome == "success" {
		bucket.SuccessCalls++
		b.result.Totals.Success++
		b.bucketDurationSum[index] += duration
		b.bucketDurationCount[index]++
		if model != "" {
			if _, exists := b.modelSuccess[model]; !exists {
				count := len(b.result.Buckets)
				b.modelSuccess[model] = make([]int, count)
				b.modelDurationSum[model] = make([]float64, count)
				b.modelDurationCount[model] = make([]int, count)
			}
			b.modelSuccess[model][index]++
			b.modelDurationSum[model][index] += float64(duration)
			b.modelDurationCount[model][index]++
		}
	} else if outcome != "excluded" && outcome != "client_canceled" && outcome != "generated_but_delivery_failed" {
		bucket.FinalFailedCalls++
		b.result.Totals.FinalFailed++
	}
	b.result.Totals.Total++
	if switchCount == 0 && attemptCount > 1 {
		switchCount = attemptCount - 1
	}
	if switchCount > 0 {
		bucket.SwitchCount += switchCount
		b.result.Switching.Count += switchCount
		b.result.Switching.Requests++
		if outcome == "success" {
			bucket.SwitchRecovered++
			b.result.Switching.Recovered++
		}
	}
	b.result.Trend.SuccessRequests[index] = bucket.SuccessCalls
	b.result.Trend.FinalFailedRequests[index] = bucket.FinalFailedCalls
}

func (b *dashboardRangeBuilder) finish() dashboardRange {
	result := b.result
	if result.Totals.Total > 0 {
		measured := result.Totals.Success + result.Totals.FinalFailed
		if measured > 0 {
			rate := float64(result.Totals.Success) * 100 / float64(measured)
			result.Totals.SuccessRate = &rate
		}
	}
	for index := range result.Buckets {
		bucket := &result.Buckets[index]
		measured := bucket.SuccessCalls + bucket.FinalFailedCalls
		if measured > 0 {
			rate := float64(bucket.SuccessCalls) * 100 / float64(measured)
			bucket.SuccessRate = &rate
			result.Trend.SuccessRate[index] = &rate
		}
		if b.bucketDurationCount[index] > 0 {
			average := float64(b.bucketDurationSum[index]) / float64(b.bucketDurationCount[index])
			bucket.AvgSuccessDurationMS = &average
		}
		if bucket.SwitchCount > 0 {
			rate := float64(bucket.SwitchRecovered) * 100 / float64(bucket.SwitchCount)
			bucket.SwitchRecoveryRate = &rate
		}
	}
	if result.Switching.Count > 0 {
		rate := float64(result.Switching.Recovered) * 100 / float64(result.Switching.Count)
		result.Switching.RecoveryRate = &rate
	}
	totalDuration := int64(0)
	for _, value := range b.bucketDurationSum {
		totalDuration += value
	}
	if result.Totals.Success > 0 {
		average := float64(totalDuration) / float64(result.Totals.Success)
		result.Totals.AvgSuccessDurationMS = &average
	}
	for model, values := range b.modelSuccess {
		result.Trend.ModelSuccessRequests[model] = values
		averages := make([]*float64, len(result.Buckets))
		for index := range averages {
			if b.modelDurationCount[model][index] > 0 {
				average := b.modelDurationSum[model][index] / float64(b.modelDurationCount[model][index])
				averages[index] = &average
			}
		}
		result.Trend.ModelAvgSuccessDuration[model] = averages
	}
	return result
}
