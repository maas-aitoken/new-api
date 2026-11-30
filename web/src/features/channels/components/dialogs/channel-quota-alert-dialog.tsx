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
import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Gauge, Send } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import type { z } from "zod";

import { Dialog } from "@/components/dialog";
import { PasswordInput } from "@/components/password-input";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Form,
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { formatQuota, formatTimestamp } from "@/lib/format";

import {
  getChannelQuotaAlert,
  saveChannelQuotaAlert,
  testChannelQuotaAlert,
  type ChannelQuotaAlertConfig,
} from "../../api";
import {
  channelQuotaAlertFormDefaults,
  channelQuotaAlertFormSchema,
  channelQuotaAlertInputFromForm,
  type ChannelQuotaAlertFormValues,
} from "../../lib/channel-quota-alert-form";

type FormInput = z.input<typeof channelQuotaAlertFormSchema>;

const channelQuotaAlertQueryKey = ["channels", "quota-alert"] as const;

/** 渠道页顶部的入口：当前小时或当天有渠道超额时带上数量。 */
export function ChannelQuotaAlertButton() {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const alert = useQuery({
    queryKey: channelQuotaAlertQueryKey,
    queryFn: getChannelQuotaAlert,
    refetchInterval: 60_000,
    meta: { errorToast: false },
  });
  const alertingCount = alert.data?.alerting?.length ?? 0;

  return (
    <>
      <Button variant="outline" onClick={() => setOpen(true)}>
        <Gauge className="h-4 w-4" />
        <span className="max-sm:hidden">{t("Quota alerts")}</span>
        {alertingCount > 0 && (
          <Badge variant="destructive" aria-label={t("Currently over limit")}>
            {alertingCount}
          </Badge>
        )}
      </Button>
      <ChannelQuotaAlertDialog
        open={open}
        onOpenChange={setOpen}
        config={alert.data}
        loadFailed={alert.isError}
      />
    </>
  );
}

/** 渠道用量超额告警：所有渠道共用的企业微信群机器人，以及已开启告警的渠道。 */
export function ChannelQuotaAlertDialog(props: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  config: ChannelQuotaAlertConfig | undefined;
  loadFailed?: boolean;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const form = useForm<FormInput, unknown, ChannelQuotaAlertFormValues>({
    resolver: zodResolver(channelQuotaAlertFormSchema),
    defaultValues: channelQuotaAlertFormDefaults(props.config),
  });

  // 打开时按服务端配置重置；配置在打开之后才加载出来时补一次。
  // 已经开始填写后，每分钟的轮询不能冲掉输入。
  const loaded = useRef<"none" | "defaults" | "config">("none");
  useEffect(() => {
    if (!props.open) {
      loaded.current = "none";
      return;
    }
    const next = props.config ? "config" : "defaults";
    if (loaded.current === next) return;
    if (loaded.current !== "none" && form.formState.isDirty) return;
    loaded.current = next;
    form.reset(channelQuotaAlertFormDefaults(props.config));
  }, [props.open, props.config, form]);

  const save = useMutation({
    mutationFn: (values: ChannelQuotaAlertFormValues) =>
      saveChannelQuotaAlert(channelQuotaAlertInputFromForm(values)),
    onSuccess: (config) => {
      queryClient.setQueryData(channelQuotaAlertQueryKey, config);
      toast.success(t("Quota alert settings saved"));
      props.onOpenChange(false);
    },
  });

  const test = useMutation({
    mutationFn: () =>
      testChannelQuotaAlert(
        form.getValues("webhook_url").trim(),
        form.getValues("mentions").trim(),
      ),
    onSuccess: () => toast.success(t("Test message sent")),
  });
  const sendTest = async () => {
    if (!(await form.trigger(["webhook_url", "mentions"]))) return;
    if (
      !form.getValues("webhook_url").trim() &&
      !form.getValues("webhook_configured")
    ) {
      form.setError("webhook_url", {
        message: "Set the webhook URL before enabling alerts",
      });
      return;
    }
    test.mutate();
  };

  const busy = save.isPending || test.isPending;
  // 没读到已保存的配置时不让保存：用默认值覆盖会把现有设置冲掉。
  const loading = !props.config && !props.loadFailed;
  const unavailable = !props.config;
  const alerting = props.config?.alerting ?? [];
  const channels = props.config?.channels ?? [];
  const usageText = (used: number, limit: number) =>
    limit > 0 ? `${formatQuota(used)} / ${formatQuota(limit)}` : "-";

  return (
    <Dialog
      open={props.open}
      onOpenChange={(open) => !save.isPending && props.onOpenChange(open)}
      title={t("Quota alerts")}
      description={t(
        "Notifies this WeCom group when a channel uses more quota in an hour or a day than the limit set on that channel, so a sudden burst of usage is noticed before it becomes a large cost. Alerts only notify and never block requests.",
      )}
      contentClassName="sm:max-w-2xl"
      footer={
        <>
          <Button
            variant="outline"
            className="sm:me-auto"
            onClick={sendTest}
            disabled={busy || unavailable}
          >
            <Send />
            {t("Send test message")}
          </Button>
          <Button
            variant="outline"
            onClick={() => props.onOpenChange(false)}
            disabled={save.isPending}
          >
            {t("Cancel")}
          </Button>
          <Button
            type="submit"
            form="channel-quota-alert-form"
            disabled={busy || unavailable}
          >
            {t("Save")}
          </Button>
        </>
      }
    >
      {loading && (
        <div className="space-y-3">
          <Skeleton className="h-9 w-full" />
          <Skeleton className="h-9 w-full" />
          <Skeleton className="h-32 w-full" />
        </div>
      )}
      {!loading && unavailable && (
        <p className="text-destructive text-sm" role="alert">
          {t("Failed to load quota alert settings")}
        </p>
      )}
      {!unavailable && (
        <Form {...form}>
          <form
            id="channel-quota-alert-form"
            className="space-y-5"
            onSubmit={form.handleSubmit((values) => save.mutate(values))}
          >
            {!props.config?.data_export_enabled && (
              <p className="text-destructive text-sm" role="alert">
                {t(
                  "Data dashboard statistics are turned off, so channel usage is not recorded and no alert can be sent. Turn them on in the system settings.",
                )}
              </p>
            )}
            {alerting.length > 0 && (
              <div className="space-y-2">
                <div className="text-sm font-medium">
                  {t("Currently over limit")}
                </div>
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>{t("Channel")}</TableHead>
                      <TableHead>{t("Period")}</TableHead>
                      <TableHead className="text-right">{t("Used")}</TableHead>
                      <TableHead className="text-right">{t("Limit")}</TableHead>
                      <TableHead>{t("Notified at")}</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {alerting.map((target) => (
                      <TableRow key={`${target.kind}/${target.channel_id}`}>
                        <TableCell>
                          {target.channel_name}
                          <span className="text-muted-foreground ms-1.5 text-xs">
                            #{target.channel_id}
                          </span>
                        </TableCell>
                        <TableCell>
                          {target.kind === "hourly" ? t("Hourly") : t("Daily")}
                        </TableCell>
                        <TableCell className="text-right text-red-600 tabular-nums dark:text-red-400">
                          {formatQuota(target.used)}
                        </TableCell>
                        <TableCell className="text-right tabular-nums">
                          {formatQuota(target.limit)}
                        </TableCell>
                        <TableCell className="text-muted-foreground tabular-nums">
                          {formatTimestamp(target.since)}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
                <p className="text-muted-foreground text-xs">
                  {t("Usage is as of the moment the notification was sent.")}
                </p>
              </div>
            )}

            <div className="space-y-2">
              <div className="text-sm font-medium">{t("Watched channels")}</div>
              {channels.length === 0 ? (
                <p className="text-muted-foreground text-sm">
                  {t(
                    "No channel has a quota alert yet. Turn on the hourly or daily alert and set its limit in the Channel Extra Settings of a channel.",
                  )}
                </p>
              ) : (
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>{t("Channel")}</TableHead>
                      <TableHead className="text-right">
                        {t("This hour (used / limit)")}
                      </TableHead>
                      <TableHead className="text-right">
                        {t("Today (used / limit)")}
                      </TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {channels.map((channel) => (
                      <TableRow key={channel.id}>
                        <TableCell>
                          {channel.name}
                          <span className="text-muted-foreground ms-1.5 text-xs">
                            #{channel.id}
                          </span>
                        </TableCell>
                        <TableCell className="text-right tabular-nums">
                          {usageText(channel.hourly_used, channel.hourly_limit)}
                        </TableCell>
                        <TableCell className="text-right tabular-nums">
                          {usageText(channel.daily_used, channel.daily_limit)}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              )}
              <p className="text-muted-foreground text-xs">
                {t(
                  "Each channel turns its hourly and daily alerts on and sets their limits in its edit page. An hour is a clock hour; a day starts at midnight server time (UTC{{offset}}). Usage is read from the data dashboard statistics, which are written every few minutes, so an alert can lag behind by that much.",
                  { offset: props.config?.utc_offset ?? "" },
                )}
              </p>
            </div>

            <div className="space-y-3">
              <div className="text-sm font-medium">
                {t("WeCom bot notifications")}
              </div>
              <FormField
                control={form.control}
                name="webhook_url"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel required>{t("Webhook URL")}</FormLabel>
                    <FormControl>
                      <PasswordInput
                        autoComplete="new-password"
                        placeholder="https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=..."
                        {...field}
                      />
                    </FormControl>
                    <FormDescription>
                      {props.config?.webhook_configured
                        ? t("Configured as {{url}}. Leave blank to keep it.", {
                            url: props.config.webhook_url,
                          })
                        : t(
                            "Not configured. Paste the webhook address of a WeCom group bot.",
                          )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
              <FormField
                control={form.control}
                name="mentions"
                render={({ field }) => (
                  <FormItem>
                    <FormLabel>{t("Mention contacts")}</FormLabel>
                    <FormControl>
                      <Input
                        placeholder="zhangsan|13800000000|@all"
                        {...field}
                      />
                    </FormControl>
                    <FormDescription>
                      {t(
                        "WeCom user IDs or mobile numbers, separated with |. Use @all to mention everyone. Leave blank to mention nobody.",
                      )}
                    </FormDescription>
                    <FormMessage />
                  </FormItem>
                )}
              />
            </div>
          </form>
        </Form>
      )}
    </Dialog>
  );
}
