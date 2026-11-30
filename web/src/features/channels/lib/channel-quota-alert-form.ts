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
import { z } from "zod";

import { isWeComGroupBotURL } from "@/features/resource-pools/lib/water-level-alert-form";

import type { ChannelQuotaAlertConfig, ChannelQuotaAlertInput } from "../api";

/** 与后端 resourcePoolAlertMaxMention 一致。 */
const MAX_MENTIONS_LENGTH = 512;

export const channelQuotaAlertFormSchema = z
  .object({
    /** 留空表示保留已保存的地址；表单里从不回填脱敏后的地址。 */
    webhook_url: z
      .string()
      .trim()
      .refine(
        (value) => value === "" || isWeComGroupBotURL(value),
        "Enter a valid WeCom group bot webhook URL",
      ),
    /** 只读：服务端是否已存有地址，不提交。 */
    webhook_configured: z.boolean(),
    mentions: z.string().trim().max(MAX_MENTIONS_LENGTH, "Value is too large"),
  })
  .superRefine((values, ctx) => {
    if (!values.webhook_url && !values.webhook_configured) {
      ctx.addIssue({
        code: "custom",
        path: ["webhook_url"],
        message: "Set the webhook URL before enabling alerts",
      });
    }
  });

export type ChannelQuotaAlertFormValues = z.infer<
  typeof channelQuotaAlertFormSchema
>;

/** 表单初值；配置还没加载出来时为空。 */
export function channelQuotaAlertFormDefaults(
  config: ChannelQuotaAlertConfig | undefined,
): ChannelQuotaAlertFormValues {
  return {
    webhook_url: "",
    webhook_configured: config?.webhook_configured ?? false,
    mentions: config?.mentions ?? "",
  };
}

/** 把表单值转成保存接口要的请求体。 */
export function channelQuotaAlertInputFromForm(
  values: ChannelQuotaAlertFormValues,
): ChannelQuotaAlertInput {
  return { webhook_url: values.webhook_url, mentions: values.mentions };
}
