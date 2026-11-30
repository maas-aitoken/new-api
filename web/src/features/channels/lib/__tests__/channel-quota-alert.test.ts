/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { beforeEach, describe, expect, test } from "vitest";

import { useSystemConfigStore } from "@/stores/system-config-store";

import { channelSchema } from "../../types";
import {
  CHANNEL_FORM_DEFAULT_VALUES,
  buildSettingJSON,
  channelFormSchema,
  transformChannelToFormDefaults,
  type ChannelFormValues,
} from "../channel-form";
import {
  channelQuotaAlertFormDefaults,
  channelQuotaAlertFormSchema,
  channelQuotaAlertInputFromForm,
} from "../channel-quota-alert-form";

const QUOTA_PER_UNIT = 500000;
const WEBHOOK =
  "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=bot-key-12345678";

beforeEach(() => {
  useSystemConfigStore.getState().setConfig({
    currency: {
      displayInCurrency: true,
      quotaDisplayType: "USD",
      quotaPerUnit: QUOTA_PER_UNIT,
      usdExchangeRate: 1,
      customCurrencySymbol: "¤",
      customCurrencyExchangeRate: 1,
    },
  });
});

function openAIForm(
  overrides: Partial<ChannelFormValues> = {},
): ChannelFormValues {
  return {
    ...CHANNEL_FORM_DEFAULT_VALUES,
    name: "OpenAI",
    type: 1,
    key: "sk-test",
    models: "gpt-4o",
    ...overrides,
  };
}

function savedSetting(form: ChannelFormValues): Record<string, unknown> {
  return JSON.parse(buildSettingJSON(channelFormSchema.parse(form)));
}

function channelWithSetting(setting: Record<string, unknown>) {
  return channelSchema.parse({
    id: 3,
    name: "OpenAI",
    type: 1,
    key: "",
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    models: "gpt-4o",
    group: "default",
    setting: JSON.stringify(setting),
  });
}

describe("channel quota alert", () => {
  test("omits quota_alert while both periods are off and empty", () => {
    expect(savedSetting(openAIForm())).not.toHaveProperty("quota_alert");
  });

  test("saves switched-on limits in quota units and keeps a switched-off one", () => {
    const setting = savedSetting(
      openAIForm({
        quota_alert_hourly_enabled: true,
        quota_alert_hourly_limit: 2.5,
        quota_alert_daily_enabled: false,
        quota_alert_daily_limit: 40,
      }),
    );
    expect(setting.quota_alert).toEqual({
      hourly: { enabled: true, limit: 2.5 * QUOTA_PER_UNIT },
      daily: { limit: 40 * QUOTA_PER_UNIT },
    });
  });

  test("requires a positive limit for a switched-on period", () => {
    const result = channelFormSchema.safeParse(
      openAIForm({ quota_alert_daily_enabled: true }),
    );
    expect(result.success).toBe(false);
    expect(result.error?.issues.map((issue) => issue.path.join("."))).toContain(
      "quota_alert_daily_limit",
    );
  });

  test("loads the saved alert when editing and keeps it on save", () => {
    const quotaAlert = {
      hourly: { enabled: true, limit: 3 * QUOTA_PER_UNIT },
      daily: { limit: 7 * QUOTA_PER_UNIT },
    };
    const defaults = transformChannelToFormDefaults(
      channelWithSetting({ quota_alert: quotaAlert }),
    );
    expect(defaults).toMatchObject({
      quota_alert_hourly_enabled: true,
      quota_alert_hourly_limit: 3,
      quota_alert_daily_enabled: false,
      quota_alert_daily_limit: 7,
    });
    expect(savedSetting({ ...openAIForm(), ...defaults }).quota_alert).toEqual(
      quotaAlert,
    );
  });
});

describe("channel quota alert webhook form", () => {
  test("never prefills the masked webhook and submits only webhook and mentions", () => {
    const values = channelQuotaAlertFormDefaults({
      webhook_url:
        "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=****5678",
      webhook_configured: true,
      mentions: "@all",
      channels: [],
      alerting: [],
      data_export_enabled: true,
      utc_offset: "+08:00",
    });
    expect(values.webhook_url).toBe("");
    expect(
      channelQuotaAlertInputFromForm(channelQuotaAlertFormSchema.parse(values)),
    ).toEqual({ webhook_url: "", mentions: "@all" });
  });

  test("requires a valid WeCom webhook when none is stored", () => {
    const values = channelQuotaAlertFormDefaults(undefined);
    expect(channelQuotaAlertFormSchema.safeParse(values).success).toBe(false);
    expect(
      channelQuotaAlertFormSchema.safeParse({ ...values, webhook_url: WEBHOOK })
        .success,
    ).toBe(true);
    expect(
      channelQuotaAlertFormSchema.safeParse({
        ...values,
        webhook_url: "https://example.com/hook",
      }).success,
    ).toBe(false);
  });
});
