package model

import (
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	clickHouseRWSplitEnv = "LOG_SQL_CLICKHOUSE_RW_SPLIT"

	clickHouseLogsWriteTable             = "buffer_logs"
	clickHouseLogsReadTable              = "view_logs_distri"
	clickHouseLogsReadTableExpr          = "`view_logs_distri` AS `logs`"
	clickHouseRelayAttemptsWriteTable    = "buffer_relay_attempts"
	clickHouseRelayAttemptsReadTable     = "view_relay_attempts_distri"
	clickHouseCapabilityEventsReadTable  = "view_capability_gate_events_distri"
	clickHouseAutoRouteLogsReadTable     = "view_auto_route_logs_distri"
	clickHouseAutoRouteFeedbackReadTable = "view_auto_route_feedbacks_distri"
	clickHouseAuditLogsReadTable         = "view_audit_logs_distri"
)

// clickHouseRWSplitEnabled 报告日志库是否开启 ClickHouse 集群读写分离模式：
// 高频日志写入本地 Buffer 表（其余低频表直写本地原表），全部查询走 Distributed 视图表，
// 并跳过单节点建表/加列 DDL 与 DELETE mutation 清理（由 DBA 统一维护集群表结构与 TTL）。
func clickHouseRWSplitEnabled() bool {
	return common.UsingLogDatabase(common.DatabaseTypeClickHouse) &&
		common.GetEnvOrDefaultBool(clickHouseRWSplitEnv, false)
}

func logWriteDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseLogsWriteTable)
	}
	return LOG_DB
}

// logReadQueryDB 为基于 Model(&Log{}) 的读取链挂上分布式视图表名，保留 AS `logs` 别名
// 以兼容全库现有的 logs.xxx 列限定符；非读写分离模式原样返回 db（保留测试 TablePrefix 等策略）。
func logReadQueryDB(db *gorm.DB) *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return db.Table(clickHouseLogsReadTableExpr)
	}
	return db
}

// logReadTableDB 替代直接调用 LOG_DB.Table("logs") 的聚合与统计查询。
func logReadTableDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseLogsReadTableExpr)
	}
	return LOG_DB.Table("logs")
}

func relayAttemptWriteDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseRelayAttemptsWriteTable)
	}
	return LOG_DB
}

func relayAttemptReadDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseRelayAttemptsReadTable)
	}
	return LOG_DB.Table("relay_attempts")
}

func capabilityGateEventReadDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseCapabilityEventsReadTable)
	}
	return LOG_DB
}

func autoRouteLogReadDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseAutoRouteLogsReadTable)
	}
	return LOG_DB
}

func autoRouteFeedbackReadDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseAutoRouteFeedbackReadTable)
	}
	return LOG_DB
}

func auditLogReadDB() *gorm.DB {
	if clickHouseRWSplitEnabled() {
		return LOG_DB.Table(clickHouseAuditLogsReadTable)
	}
	return LOG_DB
}
