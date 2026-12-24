package admin

import "time"

// beijingTime 是管理面板统一使用的中国标准时间（UTC+08:00）。
var beijingTime = time.FixedZone("Asia/Shanghai", 8*60*60)

func beijingNow() time.Time {
	return time.Now().In(beijingTime)
}

func beijingTimestamp(value time.Time) string {
	return value.In(beijingTime).Format(time.RFC3339Nano)
}

func beijingTimestampSecond(value time.Time) string {
	return value.In(beijingTime).Format(time.RFC3339)
}
