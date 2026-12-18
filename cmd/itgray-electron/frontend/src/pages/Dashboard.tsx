import React, { useEffect, useLayoutEffect, useMemo, useState } from "react";
import {
  Area,
  AreaChart,
  CartesianGrid,
  ResponsiveContainer,
  YAxis,
} from "recharts";
import { ArrowRight, Star } from "lucide-react";
import { motion, type Variants } from "framer-motion";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { GlowOrb, type OrbStatus } from "@/components/GlowOrb";
import { CountryFlag } from "@/components/controls/CountryFlag";
import { Reveal } from "@/components/controls/Reveal";
import { cn } from "@/lib/cn";
import {
  useDash,
  effectiveStatus,
  dashConnect,
  dashDisconnect,
  dashSwitchMode,
  clearLastError,
  type Mode,
  type SpeedPoint,
} from "@/lib/dashStore";
import { useIp, ipRefresh, ipReset } from "@/lib/ipStore";
import { useGeoProgress } from "@/lib/geoStore";
import { useSettings } from "@/lib/settings";
import { pickQuickSwitch } from "@/lib/quickSwitch";
import type { hub } from "@/lib/itg/models";

type ServerView = hub.ServerView;

const SNAP_EASE: [number, number, number, number] = [0.16, 1, 0.3, 1];

const containerVariants: Variants = {
  hidden: { opacity: 0 },
  show: {
    opacity: 1,
    transition: { staggerChildren: 0.08, delayChildren: 0.05 },
  },
};

const itemVariants: Variants = {
  hidden: { opacity: 0, y: 12 },
  show: {
    opacity: 1,
    y: 0,
    transition: { duration: 0.42, ease: SNAP_EASE },
  },
};

export function Dashboard() {
  const { t } = useTranslation();
  const dash = useDash();
  const ip = useIp();
  const geo = useGeoProgress();
  const [settings] = useSettings();
  const eff = effectiveStatus(dash) as OrbStatus;
  const geoLoading = eff === "connecting" && geo.active && geo.total > 0;
  const geoPct = geoLoading ? Math.round((geo.done / geo.total) * 100) : null;

  const quickSwitchServers = useMemo(
    () => pickQuickSwitch(dash.allServers, 3),
    [dash.allServers],
  );

  // Drive ipStore based on connection lifecycle.
  useLayoutEffect(() => {
    if (dash.status !== "connected") return;
    void ipRefresh();
    return ipReset;
  }, [dash.status, dash.connectedAt, dash.currentServer?.id]);

  // Tick second-resolution clock for uptime display while connected.
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (dash.status !== "connected") return;
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, [dash.status]);

  const sessionSeconds = dash.connectedAt
    ? Math.floor((now - dash.connectedAt) / 1000)
    : 0;
  const orbDisabled =
    dash.status === "connecting" || dash.status === "disconnecting";
  // The orb itself stays clickable while connecting so the attempt can be
  // cancelled; only the mode toggle and quick switch lock for the transition.
  const orbLocked = dash.status === "disconnecting";

  // Selected server is what the orb will connect to. When connected it
  // tracks currentServer; when idle/error the user picks via QuickSwitch.
  const [selectedServerId, setSelectedServerId] = useState<string | null>(null);
  const highlightedId =
    selectedServerId ?? dash.currentServer?.id ?? quickSwitchServers[0]?.id ?? null;

  const handleOrbClick = React.useCallback(async () => {
    if (eff === "idle" || eff === "error") {
      const target = highlightedId;
      if (!target) return;
      try {
        await dashConnect(target);
      } catch {
        /* lastError set */
      }
    } else if (eff === "connected" || eff === "connecting") {
      try {
        await dashDisconnect();
      } catch {
        /* lastError set */
      }
    }
  }, [eff, highlightedId]);

  async function handleModeChange(next: Mode) {
    if (next === dash.mode || orbDisabled) return;
    try {
      await dashSwitchMode(next);
    } catch {
      /* lastError set */
    }
  }

  async function handleQuickSwitch(serverId: string) {
    if (orbDisabled) return;
    setSelectedServerId(serverId);
    // When connected, swap; when idle/error, click only selects.
    if (eff === "connected" && serverId !== dash.currentServer?.id) {
      try {
        await dashConnect(serverId);
      } catch {
        /* lastError set */
      }
    }
  }

  return (
    <motion.section
      className="flex flex-col gap-5"
      variants={containerVariants}
      initial="hidden"
      animate="show"
    >
      <motion.div
        className="flex items-center justify-between"
        variants={itemVariants}
      >
        <div>
          <h1 className="text-[22px] font-semibold tracking-tight">
            {t("dashboard.title")}
          </h1>
          <p className="mt-1 text-[13px] text-white/50">
            {t("dashboard.description")}
          </p>
          {dash.status === "connected" && dash.routingMode && dash.routingMode !== "rule" && (
            <span className="mt-2 inline-flex items-center rounded-full bg-amber-500/15 px-3 py-1 text-[11.5px] font-medium text-amber-200">
              {t(`routingMode.pill.${dash.routingMode}`)}
            </span>
          )}
        </div>
        <ModeToggle
          value={dash.mode}
          onChange={handleModeChange}
          disabled={orbDisabled}
        />
      </motion.div>

      <Reveal show={!!dash.lastError}>
        <div className="mb-5 flex items-start gap-3 rounded-xl border border-[#ff9a9a]/30 bg-[#ff9a9a]/[0.06] px-4 py-3">
          <div className="flex min-w-0 flex-1 flex-col gap-0.5">
            <span className="text-[10px] font-medium uppercase tracking-[0.18em] text-[#ff9a9a]">
              {dash.lastError?.kind ?? t("dashboard.errorFallback")}
            </span>
            <span className="break-words font-mono text-[12px] text-white/85">
              {dash.lastError?.message ?? ""}
            </span>
          </div>
          <button
            onClick={clearLastError}
            className="shrink-0 rounded-md px-2 py-1 text-[11px] font-medium text-white/55 transition-colors hover:bg-white/[0.06] hover:text-white"
          >
            {t("common.dismiss")}
          </button>
        </div>
      </Reveal>

      <motion.div
        variants={itemVariants}
        className="glass-regular min-h-[200px] rounded-2xl p-7"
      >
        <div className="flex items-center gap-6">
          <div className="flex h-[140px] shrink-0 items-center">
            <GlowOrb
              status={eff}
              size={104}
              onClick={handleOrbClick}
              disabled={orbLocked}
              ariaLabel={ariaLabelFor(eff, t)}
              progress={geoPct}
            />
          </div>

          <div className="flex h-[140px] min-w-0 flex-1 flex-col gap-4">
            <StatusLine status={eff} geoPct={geoPct} />
            <ActiveRoute
              status={eff}
              mode={dash.mode}
              server={dash.currentServer}
              errorKind={dash.lastError?.kind}
            />
            {eff === "error" && (
              <button
                type="button"
                onClick={() => { void dashDisconnect().catch(() => {}); }}
                className="self-start rounded-[10px] border border-white/[0.10] bg-transparent px-3.5 py-1.5 text-xs font-medium text-white/[0.92] transition-colors hover:bg-white/[0.05]"
              >
                {t(dash.lastError?.kind === "disconnect_failed"
                  ? "dashboard.retryDisconnect"
                  : "dashboard.orb.disconnect")}
              </button>
            )}
          </div>

          <div className="h-[140px] w-px shrink-0 bg-white/10" />

          <Stats
            status={eff}
            speed={dash.speed}
            totals={dash.totals}
            sessionSeconds={sessionSeconds}
          />
        </div>
      </motion.div>

      <motion.div variants={itemVariants}>
        <QuickSwitch
          servers={quickSwitchServers}
          highlightedId={highlightedId}
          status={eff}
          onPick={handleQuickSwitch}
        />
      </motion.div>

      <motion.div variants={itemVariants} className="grid grid-cols-3 gap-4">
        <MetricChart
          status={eff}
          speed={dash.speed}
          history={dash.history}
          metric="down"
        />
        <MetricChart
          status={eff}
          speed={dash.speed}
          history={dash.history}
          metric="up"
        />
        <ConnectionInfo
          status={eff}
          server={dash.currentServer}
          mode={dash.mode}
          endpoint={dash.endpoint}
          publicIp={ip}
          dnsMode={settings.dnsMode}
          dnsCustom={settings.dnsCustom}
          helperState={dash.helperState}
        />
      </motion.div>
    </motion.section>
  );
}

function ariaLabelFor(
  status: OrbStatus,
  t: (key: string) => string,
): string {
  switch (status) {
    case "idle":
      return t("dashboard.orb.connect");
    case "connected":
      return t("dashboard.orb.disconnect");
    case "error":
      return t("dashboard.orb.retry");
    case "connecting":
      return t("dashboard.orb.cancel");
    case "disconnecting":
      return t("dashboard.orb.disconnecting");
  }
}

function StatusLine({
  status,
  geoPct,
}: {
  status: OrbStatus;
  geoPct?: number | null;
}) {
  const { t } = useTranslation();
  const label =
    geoPct != null
      ? t("dashboard.statusLine.geoLoading", { pct: geoPct })
      : {
          idle: t("dashboard.statusLine.idle"),
          connecting: t("dashboard.statusLine.connecting"),
          connected: t("dashboard.statusLine.connected"),
          disconnecting: t("dashboard.statusLine.disconnecting"),
          error: t("dashboard.statusLine.error"),
        }[status];
  const color = {
    idle: "text-white/55",
    connecting: "text-warn",
    connected: "text-success",
    disconnecting: "text-white/55",
    error: "text-[#ff9a9a]",
  }[status];

  return (
    <div className="flex h-[14px] items-center leading-none">
      <span
        className={cn(
          "text-[10px] font-medium uppercase tracking-[0.18em]",
          color,
        )}
      >
        {label}
      </span>
    </div>
  );
}

function ActiveRoute({
  status,
  mode,
  server,
  errorKind,
}: {
  status: OrbStatus;
  mode: Mode;
  server: ServerView | null;
  errorKind?: string;
}) {
  const { t } = useTranslation();
  const disconnectFailed = errorKind === "disconnect_failed";
  if (status === "idle" || status === "error" || !server) {
    return (
      <div className="flex h-[48px] flex-col">
        <div className="h-[28px] text-[24px] font-bold leading-[28px] tracking-tight">
          {status === "error"
            ? t(disconnectFailed ? "dashboard.disconnectFailed" : "dashboard.connectionFailed")
            : t("dashboard.noActiveConnection")}
        </div>
        <div className="mt-1 h-[16px] font-mono text-[12px] leading-[16px] tabular-nums text-white/55">
          {status === "error"
            ? t(disconnectFailed ? "dashboard.retryDisconnectHint" : "dashboard.clickToRetry")
            : t("dashboard.clickToConnect")}
        </div>
      </div>
    );
  }
  return (
    <div className="flex h-[48px] flex-col">
      <div className="flex h-[28px] items-center gap-2 text-[24px] font-bold leading-[28px] tracking-tight">
        {server.country && (
          <CountryFlag
            code={server.country}
            className="h-[18px] w-[27px] shrink-0 rounded-[2px] object-cover shadow-[0_0_0_1px_rgba(255,255,255,0.08)]"
          />
        )}
        <span>{server.name || server.id}</span>
      </div>
      <div className="mt-1 h-[16px] font-mono text-[12px] leading-[16px] tabular-nums text-white/55">
        {server.address || "—"} ·{" "}
        {server.latencyMs ? `${server.latencyMs} ms` : "— ms"} · {mode}
      </div>
    </div>
  );
}

function Stats({
  status,
  speed,
  totals,
  sessionSeconds,
}: {
  status: OrbStatus;
  speed: { downBps: number; upBps: number; at: number };
  totals: { down: number; up: number };
  sessionSeconds: number;
}) {
  const { t } = useTranslation();
  const live = status === "connected";
  return (
    <div className="flex h-[140px] w-[152px] shrink-0 flex-col justify-between">
      <Stat
        label={t("dashboard.stats.down")}
        value={live ? `${(speed.downBps / 125_000).toFixed(1)} Mbps` : "—"}
      />
      <Stat
        label={t("dashboard.stats.up")}
        value={live ? `${(speed.upBps / 125_000).toFixed(1)} Mbps` : "—"}
      />
      <Stat
        label={t("dashboard.stats.uptime")}
        value={live ? formatDuration(sessionSeconds) : "—"}
      />
      <Stat
        label={t("dashboard.stats.transferred")}
        value={live ? formatBytes(totals.down + totals.up) : "—"}
      />
    </div>
  );
}

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex flex-col gap-0.5">
      <div className="h-[11px] text-[9px] font-medium uppercase leading-[11px] tracking-[0.16em] text-white/40">
        {label}
      </div>
      <div className="h-[16px] font-mono text-[13px] font-semibold leading-[16px] tabular-nums text-white/90">
        {value}
      </div>
    </div>
  );
}

function ModeToggle({
  value,
  onChange,
  disabled,
}: {
  value: Mode;
  onChange: (m: Mode) => void;
  disabled?: boolean;
}) {
  const { t } = useTranslation();
  return (
    <div
      className={cn(
        "glass-regular flex gap-0 rounded-xl p-1",
        disabled && "pointer-events-none opacity-50",
      )}
    >
      {(["sysproxy", "tun"] as const).map((m) => (
        <button
          key={m}
          onClick={() => onChange(m)}
          className={cn(
            "relative rounded-lg px-3.5 py-1.5 text-[11px] font-medium transition-colors duration-standard ease-snap",
            value === m ? "text-white" : "text-white/55 hover:text-white",
          )}
        >
          {value === m && (
            <motion.div
              layoutId="mode-toggle-pill"
              className="absolute inset-0 rounded-lg bg-white/[0.14]"
              transition={{ type: "spring", stiffness: 380, damping: 32 }}
            />
          )}
          <span className="relative z-10">
            {m === "sysproxy" ? t("dashboard.mode.sysproxy") : t("dashboard.mode.tun")}
          </span>
        </button>
      ))}
    </div>
  );
}

function QuickSwitch({
  servers,
  highlightedId,
  status,
  onPick,
}: {
  servers: ServerView[];
  highlightedId: string | null;
  status: OrbStatus;
  onPick: (id: string) => void;
}) {
  const { t } = useTranslation();
  const cols =
    servers.length === 0
      ? null
      : servers.length === 1
        ? "grid-cols-1"
        : servers.length === 2
          ? "grid-cols-2"
          : "grid-cols-3";

  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center justify-between px-1">
        <span className="text-[10px] font-medium uppercase tracking-[0.18em] text-white/45">
          {t("dashboard.quickSwitch")}
        </span>
        <Link
          to="/servers"
          className="group flex items-center gap-1 rounded-md px-2 py-1 text-[11px] font-medium text-white/75 transition-colors duration-instant ease-snap hover:bg-white/[0.06] hover:text-white"
        >
          {t("dashboard.seeAll")}
          <ArrowRight className="h-3 w-3 transition-transform duration-instant ease-snap group-hover:translate-x-0.5" />
        </Link>
      </div>
      {cols === null ? (
        <QuickSwitchEmpty />
      ) : (
        <div className={cn("grid gap-3", cols)}>
          {servers.map((server) => {
            const highlighted = server.id === highlightedId;
            const active = highlighted && status === "connected";
            const selected = highlighted && !active;
            return (
              <motion.button
                key={server.id}
                onClick={() => onPick(server.id)}
                whileHover={{ y: -2 }}
                whileTap={{ scale: 0.97 }}
                transition={{ duration: 0.18, ease: [0.16, 1, 0.3, 1] }}
                className={cn(
                  "glass-regular relative flex items-center gap-3 rounded-xl px-4 py-3 text-left",
                  !highlighted && "hover:bg-white/[0.04]",
                )}
              >
                {highlighted && (
                  <motion.div
                    layoutId="quick-switch-active-ring"
                    className={cn(
                      "absolute -inset-px rounded-xl border-2",
                      active &&
                        "border-success/65 bg-success/[0.07] shadow-[0_0_22px_rgba(0,230,118,0.32),inset_0_0_18px_rgba(0,230,118,0.10)]",
                      selected && "border-white/30 bg-white/[0.04]",
                    )}
                    transition={{ type: "spring", stiffness: 380, damping: 32 }}
                  />
                )}
                {server.country && (
                  <CountryFlag
                    code={server.country}
                    className="relative z-10 h-[20px] w-[30px] shrink-0 rounded-[2px] object-cover shadow-[0_0_0_1px_rgba(255,255,255,0.08)]"
                  />
                )}
                <div className="relative z-10 flex min-w-0 flex-1 flex-col gap-0.5">
                  <div className="flex items-center gap-1.5">
                    <span className="truncate text-[13px] font-semibold">
                      {server.name || server.id}
                    </span>
                    {server.favorite && (
                      <Star
                        className="h-3 w-3 fill-warn stroke-warn"
                        strokeWidth={2}
                      />
                    )}
                  </div>
                  <span className="font-mono text-[10px] tabular-nums text-white/45">
                    {server.address}
                  </span>
                </div>
                <div className="relative z-10 flex shrink-0 flex-col items-end gap-1">
                  <span
                    className={cn(
                      "font-mono text-[11px] font-semibold tabular-nums",
                      server.latencyMs === 0
                        ? "text-white/45"
                        : server.latencyMs < 25
                          ? "text-success"
                          : server.latencyMs < 60
                            ? "text-warn"
                            : "text-white/65",
                    )}
                  >
                    {server.latencyMs ? `${server.latencyMs} ms` : "— ms"}
                  </span>
                  {active ? (
                    <motion.span
                      animate={{ opacity: [0.55, 1, 0.55] }}
                      transition={{
                        duration: 1.8,
                        repeat: Infinity,
                        ease: "easeInOut",
                      }}
                      className="flex items-center gap-1 text-[9px] font-semibold uppercase tracking-[0.16em] text-success"
                    >
                      <span className="h-1 w-1 rounded-full bg-success shadow-[0_0_4px_rgba(0,230,118,0.8)]" />
                      {t("dashboard.active")}
                    </motion.span>
                  ) : selected ? (
                    <span className="text-[9px] font-semibold uppercase tracking-[0.16em] text-white/65">
                      {t("dashboard.selected")}
                    </span>
                  ) : (
                    <span className="text-[9px] uppercase tracking-[0.14em] text-white/35">
                      {t("dashboard.tap")}
                    </span>
                  )}
                </div>
              </motion.button>
            );
          })}
        </div>
      )}
    </div>
  );
}

function QuickSwitchEmpty() {
  const { t } = useTranslation();
  return (
    <div
      role="status"
      aria-live="polite"
      aria-label={t("dashboard.noServers")}
      className="glass-regular flex items-center justify-between gap-4 rounded-xl px-5 py-4"
    >
      <div className="flex flex-col gap-1">
        <span className="text-[13px] font-semibold text-white/85">
          {t("dashboard.noServers")}
        </span>
        <span className="text-[11px] text-white/55">
          {t("dashboard.noServersHint")}
        </span>
      </div>
      <div className="flex items-center gap-2">
        <Link
          to="/subscriptions"
          className="rounded-md bg-white/[0.08] px-3 py-1.5 text-[11px] font-medium text-white/85 hover:bg-white/[0.12]"
        >
          {t("dashboard.addSubscription")}
        </Link>
        <Link
          to="/servers"
          className="rounded-md px-3 py-1.5 text-[11px] font-medium text-white/65 hover:bg-white/[0.06] hover:text-white"
        >
          {t("dashboard.browse")}
        </Link>
      </div>
    </div>
  );
}

function MetricChart({
  status,
  speed,
  history,
  metric,
}: {
  status: OrbStatus;
  speed: { downBps: number; upBps: number; at: number };
  history: SpeedPoint[];
  metric: "down" | "up";
}) {
  const { t } = useTranslation();
  const live = status === "connected";
  const currentMbps = live
    ? (metric === "down" ? speed.downBps : speed.upBps) / 125_000
    : 0;
  const histKey = metric === "down" ? "downBps" : "upBps";
  const peakMbps = history.length
    ? Math.max(0, ...history.map((p) => p[histKey] / 125_000))
    : 0;
  const label =
    metric === "down" ? t("dashboard.metric.down") : t("dashboard.metric.up");
  const color = metric === "down" ? "#00e892" : "#7ed4ff";
  const gradId = `grad-${metric}`;

  // history needs a per-metric Mbps key for recharts dataKey
  const data = useMemo(
    () => history.map((p) => ({ t: p.t, value: p[histKey] / 125_000 })),
    [history, histKey],
  );

  return (
    <div className="glass-regular flex flex-col gap-3 rounded-2xl p-6">
      <div className="flex items-center justify-between">
        <span className="text-[10px] font-medium uppercase tracking-[0.18em] text-white/45">
          {label}
        </span>
        <div className="flex items-baseline gap-3">
          {live && peakMbps > 0 && (
            <span className="font-mono text-[10px] tabular-nums text-white/35">
              {t("dashboard.peak", { n: peakMbps.toFixed(0) })}
            </span>
          )}
          <motion.span
            key={live ? currentMbps.toFixed(1) : "idle"}
            initial={{ opacity: 0.55 }}
            animate={{ opacity: 1 }}
            transition={{ duration: 0.35, ease: SNAP_EASE }}
            className="font-mono text-[12px] tabular-nums"
            style={{ color: live ? color : "rgba(255,255,255,0.3)" }}
          >
            {live ? `${currentMbps.toFixed(1)} Mbps` : "— Mbps"}
          </motion.span>
        </div>
      </div>
      <div className="h-[140px]">
        {live && data.length > 1 ? (
          <ResponsiveContainer width="100%" height="100%">
            <AreaChart
              data={data}
              margin={{ top: 5, right: 6, bottom: 0, left: 0 }}
            >
              <defs>
                <linearGradient id={gradId} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="0%" stopColor={color} stopOpacity={0.45} />
                  <stop offset="100%" stopColor={color} stopOpacity={0} />
                </linearGradient>
              </defs>
              <CartesianGrid
                strokeDasharray="3 3"
                stroke="rgba(255,255,255,0.06)"
                horizontal
                vertical={false}
              />
              <YAxis
                domain={[0, (max: number) => Math.ceil(max * 1.15)]}
                tick={{
                  fontSize: 9,
                  fill: "rgba(255,255,255,0.4)",
                  fontFamily: "ui-monospace, monospace",
                }}
                axisLine={false}
                tickLine={false}
                width={32}
                tickFormatter={(v) => (v >= 1 ? v.toFixed(0) : "")}
              />
              <Area
                type="monotone"
                dataKey="value"
                stroke={color}
                strokeWidth={2}
                fill={`url(#${gradId})`}
                isAnimationActive={false}
              />
            </AreaChart>
          </ResponsiveContainer>
        ) : (
          <div className="flex h-full items-center justify-center text-[12px] text-white/35">
            {live
              ? t("dashboard.collecting")
              : metric === "down"
                ? t("dashboard.graphHintDown")
                : t("dashboard.graphHintUp")}
          </div>
        )}
      </div>
    </div>
  );
}

function ConnectionInfo({
  status,
  server,
  mode,
  endpoint,
  publicIp,
  dnsMode,
  dnsCustom,
  helperState,
}: {
  status: OrbStatus;
  server: ServerView | null;
  mode: Mode;
  endpoint: { socksPort: number; httpPort: number } | null;
  publicIp: { value: string | null; loading: boolean; error: string | null };
  dnsMode: string;
  dnsCustom: string;
  helperState: "running" | "stopped" | "missing";
}) {
  const { t } = useTranslation();
  const live = status === "connected";
  const dash = "—";

  const protocol = server?.security
    ? `VLESS · ${capitalizeFirst(server.security)}`
    : dash;
  const transport = server?.transport ?? dash;

  const dns =
    dnsMode === "custom" && dnsCustom.trim() ? dnsCustom : t("dashboard.auto");

  const helperColor = {
    running: "bg-success",
    stopped: "bg-warn",
    missing: "bg-[#ff9a9a]",
  }[helperState];

  const ipNode: React.ReactNode = !live
    ? dash
    : publicIp.loading
      ? <span className="opacity-55">{t("dashboard.resolving")}</span>
      : publicIp.error
        ? dash
        : publicIp.value
          ? (
            <>
              {publicIp.value}
              {server?.country && (
                <>
                  {" · "}
                  <CountryFlag
                    code={server.country}
                    className="inline-block h-[10px] w-[15px] rounded-[2px] align-[-1px] shadow-[0_0_0_1px_rgba(255,255,255,0.08)]"
                  />
                </>
              )}
            </>
          )
          : dash;

  const rows: Array<{ label: string; value: React.ReactNode }> = [
    { label: t("dashboard.conn.protocol"), value: live ? protocol : dash },
    { label: t("dashboard.conn.transport"), value: live ? transport : dash },
    { label: t("dashboard.conn.publicIp"), value: ipNode },
    { label: t("dashboard.conn.dns"), value: dns },
  ];

  if (live && mode === "sysproxy" && endpoint) {
    rows.push({
      label: "SOCKS5",
      value: `127.0.0.1:${endpoint.socksPort}`,
    });
    rows.push({
      label: "HTTP",
      value: `127.0.0.1:${endpoint.httpPort}`,
    });
  }

  return (
    <div className="glass-regular flex h-full flex-col gap-3 rounded-2xl p-6">
      <div className="text-[10px] font-medium uppercase tracking-[0.18em] text-white/45">
        {t("dashboard.conn.connection")}
      </div>
      <div className="flex flex-col gap-2.5">
        {rows.map((row) => (
          <div
            key={row.label}
            className="flex items-baseline justify-between gap-3"
          >
            <span className="text-[10px] font-medium uppercase tracking-[0.14em] text-white/40">
              {row.label}
            </span>
            <span className="font-mono text-[11px] tabular-nums text-white/85">
              {row.value}
            </span>
          </div>
        ))}
      </div>
      <div className="mt-auto flex items-center justify-between gap-3 border-t border-white/[0.08] pt-3">
        <span className="text-[10px] font-medium uppercase tracking-[0.14em] text-white/40">
          {t("dashboard.conn.helper")}
        </span>
        <span className="flex items-center gap-1.5 font-mono text-[11px] text-white/85">
          <span
            className={cn(
              "inline-block h-1.5 w-1.5 rounded-full",
              helperColor,
            )}
          />
          {t(`status.${helperState}`)}
        </span>
      </div>
    </div>
  );
}

function capitalizeFirst(s: string): string {
  if (!s) return "";
  return s.charAt(0).toUpperCase() + s.slice(1);
}

function formatDuration(s: number): string {
  const safe = Math.max(0, Math.floor(s));
  const hh = String(Math.floor(safe / 3600)).padStart(2, "0");
  const mm = String(Math.floor((safe % 3600) / 60)).padStart(2, "0");
  const ss = String(safe % 60).padStart(2, "0");
  return `${hh}:${mm}:${ss}`;
}

function formatBytes(bytes: number): string {
  if (bytes === 0) return "0 B";
  const KB = 1024;
  const MB = KB * 1024;
  const GB = MB * 1024;
  if (bytes < KB) return `${bytes.toFixed(0)} B`;
  if (bytes < MB) return `${(bytes / KB).toFixed(0)} KB`;
  if (bytes < GB) return `${(bytes / MB).toFixed(1)} MB`;
  return `${(bytes / GB).toFixed(2)} GB`;
}
