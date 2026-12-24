package i18n

// Message keys of i18n/locales/*.yaml, for text the backend translates itself:
// errors returned to AI clients, emails and notifications. Web console messages
// are not listed here; the web console translates them (see common.Message).

// Errors returned to AI clients
const (
	MsgDatabaseError          = "common.database_error"
	MsgAuthUserBanned         = "auth.user_banned"
	MsgTokenGetInfoFailed     = "token.get_info_failed"
	MsgTokenInvalid           = "token.invalid"
	MsgTokenNotProvided       = "token.not_provided"
	MsgTokenStatusUnavailable = "token.status_unavailable"

	MsgAuthClientIPUnresolved     = "auth.client_ip_unresolved"
	MsgAuthTokenIPNotAllowed      = "auth.token_ip_not_allowed"
	MsgAuthTokenGroupForbidden    = "auth.token_group_forbidden"
	MsgAuthTokenGroupDeprecated   = "auth.token_group_deprecated"
	MsgAuthChannelSelectForbidden = "auth.channel_select_forbidden"

	MsgRateLimitReached         = "rate_limit.reached"
	MsgRateLimitTotalReached    = "rate_limit.total_reached"
	MsgRateLimitTokenRPMReached = "rate_limit.token_rpm_reached"
	MsgRateLimitTokenTPMReached = "rate_limit.token_tpm_reached"

	MsgDistributorInvalidRequest                 = "distributor.invalid_request"
	MsgDistributorInvalidChannelId               = "distributor.invalid_channel_id"
	MsgDistributorChannelDisabled                = "distributor.channel_disabled"
	MsgDistributorLockedChannelUnavailable       = "distributor.locked_channel_unavailable"
	MsgDistributorTokenNoModelAccess             = "distributor.token_no_model_access"
	MsgDistributorTokenModelForbidden            = "distributor.token_model_forbidden"
	MsgDistributorTokenAutoForbidden             = "distributor.token_auto_forbidden"
	MsgDistributorSmartKeyGeminiUnsupported      = "distributor.smart_key_gemini_unsupported"
	MsgDistributorSmartKeyCompletionsUnsupported = "distributor.smart_key_completions_unsupported"
	MsgDistributorHybridAutoUnsupportedFormat    = "distributor.hybrid_auto_unsupported_format"
	MsgDistributorModelNameRequired              = "distributor.model_name_required"
	MsgDistributorInvalidPlayground              = "distributor.invalid_playground_request"
	MsgDistributorGroupAccessDenied              = "distributor.group_access_denied"
	MsgDistributorGetChannelFailed               = "distributor.get_channel_failed"
	MsgDistributorModelNotFound                  = "distributor.model_not_found"
	MsgDistributorNoAvailableChannel             = "distributor.no_available_channel"
	MsgDistributorNoAvailableChannelTaskPlugin   = "distributor.no_available_channel_task_plugin"
	MsgDistributorInvalidParseModel              = "distributor.invalid_request_parse_model"

	MsgQuotaUserInsufficient                 = "quota.user_insufficient"
	MsgQuotaPreConsumeInsufficient           = "quota.pre_consume_insufficient"
	MsgQuotaSubscriptionInsufficient         = "quota.subscription_insufficient"
	MsgRelayModelPriceNotConfigured          = "relay.model_price_not_configured"
	MsgRelayModelPriceNotConfiguredAdmin     = "relay.model_price_not_configured_admin"
	MsgRelayTaskUsagePriceUnsupported        = "relay.task_usage_price_unsupported"
	MsgRelaySharedTaskPriceNeedsOverride     = "relay.shared_task_price_needs_override"
	MsgRelayTaskPriceNotConfigured           = "relay.task_price_not_configured"
	MsgRelayTaskChannelDisabled              = "relay.task_channel_disabled"
	MsgRelayGroupSaturated                   = "relay.group_saturated"
	MsgRelayGroupUpstreamSaturated           = "relay.group_upstream_saturated"
	MsgRelayRetryGetChannelFailed            = "relay.retry_get_channel_failed"
	MsgRelayRetryNoAvailableChannel          = "relay.retry_no_available_channel"
	MsgRelayAccessTokenUnsupported           = "relay.access_token_unsupported"
	MsgRelayRequestRejected                  = "relay.request_rejected"
	MsgRelayRequestPluginFailed              = "relay.request_plugin_failed"
	MsgRelayResponseRejected                 = "relay.response_rejected"
	MsgRelaySmartKeyResponsesWSUnsupported   = "relay.smart_key_responses_websocket_unsupported"
	MsgRelayHybridAutoResponsesWSUnsupported = "relay.hybrid_auto_responses_websocket_unsupported"
	MsgRelayUpstreamRefused                  = "relay.upstream_refused"
)

// Emails and the name of the token created at registration, in the
// recipient's language
const (
	MsgUserDefaultTokenName = "user.default_token_name"

	MsgEmailVerificationSubject  = "email.verification.subject"
	MsgEmailVerificationGreeting = "email.verification.greeting"
	MsgEmailVerificationCode     = "email.verification.code"
	MsgEmailVerificationValidity = "email.verification.validity"

	MsgEmailPasswordResetSubject      = "email.password_reset.subject"
	MsgEmailPasswordResetGreeting     = "email.password_reset.greeting"
	MsgEmailPasswordResetLink         = "email.password_reset.link"
	MsgEmailPasswordResetLinkFallback = "email.password_reset.link_fallback"
	MsgEmailPasswordResetValidity     = "email.password_reset.validity"

	MsgEmailBindingSubject     = "email.binding.subject"
	MsgEmailBindingNewIntro    = "email.binding.new_intro"
	MsgEmailBindingOldIntro    = "email.binding.old_intro"
	MsgEmailBindingCode        = "email.binding.code"
	MsgEmailBindingNewValidity = "email.binding.new_validity"
	MsgEmailBindingOldValidity = "email.binding.old_validity"

	MsgEmailStepUpSubject = "email.step_up.subject"
	MsgEmailStepUpIntro   = "email.step_up.intro"

	MsgEmailSecurityNoticeSubject = "email.security_notice.subject"
	MsgEmailSecurityNoticeChanged = "email.security_notice.changed"
	MsgEmailSecurityNoticeAdvice  = "email.security_notice.advice"

	MsgSecurityEventPasswordUpdated      = "email.security_event.password_updated"
	MsgSecurityEventEmailChangeRequested = "email.security_event.email_change_requested"
	MsgSecurityEventEmailChanged         = "email.security_event.email_changed"
	MsgSecurityEventEmailConfirmed       = "email.security_event.email_confirmed"
	MsgSecurityEventLoginLinked          = "email.security_event.login_linked"
	MsgSecurityEventLoginUnlinked        = "email.security_event.login_unlinked"
	MsgSecurityEventWeChatLinked         = "email.security_event.wechat_linked"
)

// Usage API (GET /api/usage/analytics) errors returned to scripts
const (
	MsgUsageAPIInvalidUser      = "usage_api.invalid_user"
	MsgUsageAPIInvalidToken     = "usage_api.invalid_token"
	MsgUsageAPIKeySelector      = "usage_api.key_selector"
	MsgUsageAPIAmbiguousToken   = "usage_api.ambiguous_token"
	MsgUsageAPIInvalidScope     = "usage_api.invalid_scope"
	MsgUsageAPIInvalidStart     = "usage_api.invalid_start"
	MsgUsageAPIInvalidEnd       = "usage_api.invalid_end"
	MsgUsageAPIInvalidRange     = "usage_api.invalid_range"
	MsgUsageAPIRangeTooLong     = "usage_api.range_too_long"
	MsgUsageAPIUnknownPlatform  = "usage_api.unknown_platform"
	MsgUsageAPIOrgRequiresTeam  = "usage_api.org_requires_team"
	MsgUsageAPIAllUsersRequired = "usage_api.all_users_required"
	MsgUsageAPINoTeam           = "usage_api.no_team"
	MsgUsageAPIOrgForbidden     = "usage_api.org_forbidden"
	MsgUsageAPIFailed           = "usage_api.failed"
	MsgUsageAPIInvalidMonth     = "usage_api.invalid_month"
	MsgUsageAPIUnbilled         = "usage_api.unbilled"
)

// Low-quota notices, in the recipient's saved language
const (
	MsgNotifyQuotaLowTitle             = "notify.quota_low_title"
	MsgNotifySubscriptionQuotaLowTitle = "notify.subscription_quota_low_title"
	MsgNotifyQuotaLowBark              = "notify.quota_low_bark"
	MsgNotifyQuotaLowGotify            = "notify.quota_low_gotify"
	MsgNotifyQuotaLowEmail             = "notify.quota_low_email"
)

// Quota increase notices sent to the cloud platform, in DEFAULT_LANGUAGE
const (
	MsgNotifyQuotaIncreased      = "notify.quota_increased"
	MsgNotifyQuotaIncreasedFirst = "notify.quota_increased_first"
	MsgNotifyQuotaAutoIncreased  = "notify.quota_auto_increased"
	MsgNotifyQuotaAutoLeader     = "notify.quota_auto_increased_leader" // the same raise as told to the TL
	MsgNotifyQuotaUnlimited      = "notify.quota_unlimited"
	MsgNotifyQuotaUsageAlert     = "notify.quota_usage_alert"

	// Quota manager notices (quota_tier_setting.managers_enabled)
	MsgNotifyQuotaAutoLeaderManage        = "notify.quota_auto_increased_leader_manage"
	MsgNotifyQuotaUsageAlertLocked        = "notify.quota_usage_alert_locked"
	MsgNotifyQuotaTierLocked              = "notify.quota_tier_locked"
	MsgNotifyQuotaTierLockedLeader        = "notify.quota_tier_locked_leader"
	MsgNotifyQuotaPolicyChanged           = "notify.quota_policy_changed"
	MsgNotifyQuotaPolicyChangedLeader     = "notify.quota_policy_changed_leader"
	MsgNotifyQuotaPolicyLocked            = "notify.quota_policy_locked"
	MsgNotifyQuotaPolicyUnlocked          = "notify.quota_policy_unlocked"
	MsgNotifyQuotaIncreaseRequestedLeader = "notify.quota_increase_requested_leader"
	MsgNotifyQuotaTierDropped             = "notify.quota_tier_dropped"
	MsgNotifyQuotaActorAdmin              = "notify.quota_actor_admin"      // an administrator who does not manage the member
	MsgNotifyQuotaIncreasedManage         = "notify.quota_increased_manage" // with quota managers: says where to change it
	MsgNotifyQuotaIncreasedFirstManage    = "notify.quota_increased_first_manage"
	MsgNotifyQuotaContact                 = "notify.quota_contact"
	MsgNotifyQuotaContactSeparator        = "notify.quota_contact_separator"
	MsgNotifyQuotaContactAdmin            = "notify.quota_contact_admin"
	// MsgQuotaTierLocked is the error a locked user's API client gets, in the client's language.
	MsgQuotaTierLocked = "quota.tier_locked"

	MsgNotifyTokenDailySpend = "notify.token_daily_spend"

	// User channel rate limit: notices to the employee, in DEFAULT_LANGUAGE.
	MsgNotifyUserChannelRPMWarningFallback = "notify.user_channel_rpm_warning_fallback"
	MsgNotifyUserChannelRPMWarningSelfOnly = "notify.user_channel_rpm_warning_self_only"
	MsgNotifyUserChannelRPMSwitched        = "notify.user_channel_rpm_switched"
	MsgUserChannelRPMDurationMinutes       = "user_channel_rpm.duration_minutes"
	MsgUserChannelRPMDurationSeconds       = "user_channel_rpm.duration_seconds"
)

// User channel rate limit: errors returned to AI clients.
const (
	MsgUserChannelRPMExceeded             = "user_channel_rpm.exceeded"
	MsgUserChannelRPMHold                 = "user_channel_rpm.hold"
	MsgUserChannelRPMBusy                 = "user_channel_rpm.busy"
	MsgUserChannelRPMFallbackUnavailable  = "user_channel_rpm.fallback_unavailable"
	MsgUserChannelRPMSelfUnavailable      = "user_channel_rpm.self_unavailable"
	MsgUserChannelRPMUnavailable          = "user_channel_rpm.unavailable"
	MsgUserChannelRPMScopeViolation       = "user_channel_rpm.scope_violation"
	MsgUserChannelRPMWebSocketUnsupported = "user_channel_rpm.websocket_unsupported"
)

// Resource pool water level notices sent to the WeCom group bot, in
// DEFAULT_LANGUAGE
const (
	MsgResourcePoolAlertHeader       = "resource_pool.alert_header"
	MsgResourcePoolAlertExceeded     = "resource_pool.alert_exceeded"
	MsgResourcePoolAlertRecovered    = "resource_pool.alert_recovered"
	MsgResourcePoolAlertTargetGroup  = "resource_pool.alert_target_group"
	MsgResourcePoolAlertTargetWindow = "resource_pool.alert_target_window"
	// Claude channel groups are judged by remaining credits.
	MsgResourcePoolAlertRemainingExceeded  = "resource_pool.alert_remaining_exceeded"
	MsgResourcePoolAlertRemainingRecovered = "resource_pool.alert_remaining_recovered"
	MsgResourcePoolAlertTest               = "resource_pool.alert_test"
)

// Channel quota usage notices sent to the WeCom group bot, in
// DEFAULT_LANGUAGE
const (
	MsgChannelQuotaAlertHeader = "channel_quota.alert_header"
	MsgChannelQuotaAlertHourly = "channel_quota.alert_hourly"
	MsgChannelQuotaAlertDaily  = "channel_quota.alert_daily"
	MsgChannelQuotaAlertTest   = "channel_quota.alert_test"
)

// Channel notices sent to administrators who receive them and to model update
// watchers
const (
	MsgChannelNotifyDisabledSubject  = "channel.notify_disabled_subject"
	MsgChannelNotifyDisabledContent  = "channel.notify_disabled_content"
	MsgChannelNotifyEnabledSubject   = "channel.notify_enabled_subject"
	MsgChannelNotifyEnabledContent   = "channel.notify_enabled_content"
	MsgChannelNotifyScheduledSubject = "channel.notify_scheduled_subject"
	MsgChannelTestCompletedSubject   = "channel.test_completed_subject"
	MsgChannelTestCompletedContent   = "channel.test_completed_content"
	MsgChannelResponseTimeExceeded   = "channel.response_time_exceeded"

	MsgChannelUpstreamUpdateNotifySubject   = "channel.upstream_update_notify_subject"
	MsgChannelUpstreamUpdateSummary         = "channel.upstream_update_summary"
	MsgChannelUpstreamUpdateChangedChannels = "channel.upstream_update_changed_channels"
	MsgChannelUpstreamUpdateMoreChannels    = "channel.upstream_update_more_channels"
	MsgChannelUpstreamUpdateAddedModels     = "channel.upstream_update_added_models"
	MsgChannelUpstreamUpdateRemovedModels   = "channel.upstream_update_removed_models"
	MsgChannelUpstreamUpdateFailedChannels  = "channel.upstream_update_failed_channels"
	MsgChannelUpstreamUpdateMoreOmitted     = "channel.upstream_update_more_omitted"
)
