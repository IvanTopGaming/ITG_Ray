import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { eventHandlers, getSnapshotMock, runConnectMock, runDisconnectMock, testLatencyMock, claimAutoConnectMock } = vi.hoisted(() => ({
  eventHandlers: {} as Record<string, (...args: any[]) => void>,
  getSnapshotMock: vi.fn(),
  runConnectMock: vi.fn(),
  runDisconnectMock: vi.fn(),
  testLatencyMock: vi.fn(),
  claimAutoConnectMock: vi.fn(),
}));

vi.mock("@/lib/itg/runtime", () => ({
  EventsOn: (name: string, cb: (...args: any[]) => void) => {
    eventHandlers[name] = cb;
    return () => { delete eventHandlers[name]; };
  },
}));

vi.mock("@/lib/itg/AppService", () => ({
  GetSnapshot: () => getSnapshotMock(),
  ClaimAutoConnect: () => claimAutoConnectMock(),
}));

vi.mock("@/lib/itg/RunService", () => ({
  Connect: (id: string, mode: string) => runConnectMock(id, mode),
  Disconnect: () => runDisconnectMock(),
}));

vi.mock("@/lib/itg/ServersService", () => ({
  TestLatency: (id: string) => testLatencyMock(id),
}));

import {
  __resetForTest,
  __bootstrapForTest,
  effectiveStatus,
  getDashState,
  dashConnect,
  dashDisconnect,
  dashSwitchMode,
  dashReconnect,
  clearLastError,
  type ChainStatus,
} from "./dashStore";

function fireEvent(name: string, payload: any) {
  const cb = eventHandlers[name];
  if (!cb) throw new Error(`no handler registered for ${name}`);
  cb(payload);
}

const baseSnapshot = {
  status: "idle",
  currentServer: null,
  mode: "tun",
  speeds: { upBps: 0, downBps: 0, at: new Date().toISOString() },
  helperState: "running",
  servers: [],
  subs: [],
  settings: {},
  onboarded: true,
  version: "test",
};

beforeEach(() => {
  for (const k of Object.keys(eventHandlers)) delete eventHandlers[k];
  getSnapshotMock.mockReset();
  runConnectMock.mockReset();
  runDisconnectMock.mockReset();
  testLatencyMock.mockReset();
  testLatencyMock.mockResolvedValue(undefined);
  claimAutoConnectMock.mockReset();
  // Default: main grants this launch its one auto-connect.
  claimAutoConnectMock.mockResolvedValue(true);
  localStorage.clear();
  __resetForTest();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("dashStore — bootstrap", () => {
  it("seeds state from GetSnapshot on first read", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      status: "idle",
      mode: "sysproxy",
      servers: [{ id: "a", name: "A", favorite: true, latencyMs: 10 }],
    });
    await __bootstrapForTest();
    const state = getDashState();
    expect(state.bootstrapped).toBe(true);
    expect(state.status).toBe("idle");
    expect(state.mode).toBe("sysproxy");
    expect(state.allServers).toHaveLength(1);
  });

  it("sets lastError when snapshot fetch fails", async () => {
    getSnapshotMock.mockRejectedValue(new Error("disk read failed"));
    await __bootstrapForTest();  // bootstrap catches the error internally; this resolves
    const state = getDashState();
    expect(state.bootstrapped).toBe(false);
    expect(state.lastError?.message).toContain("disk read failed");
  });
});

describe("dashStore — vpn:status", () => {
  it("connecting transition updates status only", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connecting" });
    expect(getDashState().status).toBe("connecting");
    expect(getDashState().currentServer).toBeNull();
  });

  it("connected transition resolves server from cache and sets connectedAt", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 30 }],
    });
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "s1", mode: "tun" });
    const st = getDashState();
    expect(st.status).toBe("connected");
    expect(st.currentServer?.name).toBe("DE");
    expect(st.connectedAt).not.toBeNull();
  });

  it("connected event carrying connectedAt uses the payload timestamp", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    // Pretend the chain has been running for 2 hours — Reconcile sends
    // this so the duration counter resumes from the original session
    // start instead of restarting at zero on every GUI relaunch.
    const sessionStart = Date.now() - 2 * 60 * 60 * 1000;
    fireEvent("vpn:status", {
      status: "connected",
      serverId: "s1",
      mode: "tun",
      connectedAt: sessionStart,
    });
    expect(getDashState().connectedAt).toBe(sessionStart);
  });

  it("connected event without connectedAt falls back to Date.now()", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    const before = Date.now();
    fireEvent("vpn:status", { status: "connected", serverId: "s1", mode: "tun" });
    const after = Date.now();
    const ts = getDashState().connectedAt!;
    expect(ts).toBeGreaterThanOrEqual(before);
    expect(ts).toBeLessThanOrEqual(after);
  });

  it("connected with cache miss falls back to {id, name=''}", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "missing", mode: "tun" });
    const st = getDashState();
    expect(st.currentServer?.id).toBe("missing");
    expect(st.currentServer?.name).toBe("");
  });

  it("idle transition clears history/totals/connectedAt", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 0 }],
    });
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "s1" });
    fireEvent("vpn:speed", { downBps: 1000, upBps: 500 });
    expect(getDashState().history).toHaveLength(1);
    fireEvent("vpn:status", { status: "idle" });
    const st = getDashState();
    expect(st.history).toEqual([]);
    expect(st.totals).toEqual({ down: 0, up: 0 });
    expect(st.connectedAt).toBeNull();
  });
});

describe("dashStore — vpn:speed", () => {
  beforeEach(async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "s1" });
  });

  it("ignores samples when not connected", () => {
    fireEvent("vpn:status", { status: "idle" });
    fireEvent("vpn:speed", { downBps: 999, upBps: 999 });
    expect(getDashState().history).toEqual([]);
  });

  it("caps the ring buffer at 60", () => {
    for (let i = 0; i < 65; i++) {
      fireEvent("vpn:speed", { downBps: i, upBps: i });
    }
    expect(getDashState().history).toHaveLength(60);
    expect(getDashState().history[0].downBps).toBe(5);
    expect(getDashState().history[59].downBps).toBe(64);
  });

  it("accumulates totals", () => {
    fireEvent("vpn:speed", { downBps: 100, upBps: 50 });
    fireEvent("vpn:speed", { downBps: 200, upBps: 100 });
    expect(getDashState().totals).toEqual({ down: 300, up: 150 });
  });
});

describe("dashStore — chain:error", () => {
  it("sets lastError without changing status", async () => {
    getSnapshotMock.mockResolvedValue({ ...baseSnapshot, status: "connecting" });
    await __bootstrapForTest();
    fireEvent("chain:error", { kind: "bringup_failed", message: "tunnel up failed" });
    const st = getDashState();
    expect(st.status).toBe("connecting");
    expect(st.lastError?.kind).toBe("bringup_failed");
    expect(st.lastError?.message).toBe("tunnel up failed");
  });
});

// The banner showing the most recent chain failure must survive a GUI
// restart (user closes the window mid-failure to inspect the error
// later, or relaunches expecting context for why their session ended).
// dashStore writes lastError to localStorage; the in-memory store seeds
// from localStorage on initialState() with a TTL gate to drop stale
// entries from days-ago crashes.
describe("dashStore — chain:error persistence", () => {
  const KEY = "itg.dashStore.lastError";

  it("persists lastError to localStorage on chain:error", async () => {
    fireEvent("chain:error", { kind: "bringup_failed", message: "tunnel up failed" });
    const raw = localStorage.getItem(KEY);
    expect(raw).not.toBeNull();
    const parsed = JSON.parse(raw!);
    expect(parsed.kind).toBe("bringup_failed");
    expect(parsed.message).toBe("tunnel up failed");
    expect(typeof parsed.at).toBe("number");
  });

  it("rehydrates lastError from localStorage on initialState", () => {
    localStorage.setItem(
      KEY,
      JSON.stringify({ kind: "chain_crashed", message: "xray died", at: Date.now() }),
    );
    __resetForTest();
    expect(getDashState().lastError).toMatchObject({
      kind: "chain_crashed",
      message: "xray died",
    });
  });

  it("drops persisted error older than the 1h TTL", () => {
    const twoHoursAgo = Date.now() - 2 * 60 * 60 * 1000;
    localStorage.setItem(
      KEY,
      JSON.stringify({ kind: "x", message: "y", at: twoHoursAgo }),
    );
    __resetForTest();
    expect(getDashState().lastError).toBeNull();
    expect(localStorage.getItem(KEY)).toBeNull();
  });

  it("clearLastError removes the localStorage entry", async () => {
    fireEvent("chain:error", { kind: "x", message: "y" });
    expect(localStorage.getItem(KEY)).not.toBeNull();
    (await import("./dashStore")).clearLastError();
    expect(localStorage.getItem(KEY)).toBeNull();
  });
});

describe("dashStore — helper:state", () => {
  it("updates helperState", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("helper:state", { state: "stopped" });
    expect(getDashState().helperState).toBe("stopped");
  });
});

describe("dashStore — sub:synced", () => {
  it("refreshes allServers from a fresh snapshot", async () => {
    getSnapshotMock.mockResolvedValueOnce({ ...baseSnapshot, servers: [] });
    await __bootstrapForTest();
    expect(getDashState().allServers).toHaveLength(0);

    getSnapshotMock.mockResolvedValueOnce({
      ...baseSnapshot,
      servers: [{ id: "new1", name: "New", favorite: false, latencyMs: 0 }],
    });
    fireEvent("sub:synced", {});
    await Promise.resolve();
    await Promise.resolve();
    expect(getDashState().allServers).toHaveLength(1);
    expect(getDashState().allServers[0].id).toBe("new1");
  });
});

describe("dashStore — servers:changed", () => {
  it("refreshes allServers from a fresh snapshot", async () => {
    getSnapshotMock.mockResolvedValueOnce({ ...baseSnapshot, servers: [] });
    await __bootstrapForTest();
    expect(getDashState().allServers).toHaveLength(0);

    getSnapshotMock.mockResolvedValueOnce({
      ...baseSnapshot,
      servers: [{ id: "m1", name: "Manual", favorite: false, latencyMs: 0 }],
    });
    fireEvent("servers:changed", {});
    await Promise.resolve();
    await Promise.resolve();
    expect(getDashState().allServers).toHaveLength(1);
    expect(getDashState().allServers[0].id).toBe("m1");
  });
});

describe("dashStore — probe:result", () => {
  it("leaves unmeasured servers alone on bootstrap", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [
        { id: "a", name: "A", favorite: false, latencyMs: 0 },
        { id: "b", name: "B", favorite: false, latencyMs: 50 },
      ],
    });
    await __bootstrapForTest();
    expect(testLatencyMock).not.toHaveBeenCalled();
  });

  it("does NOT fire TestLatency when every server is already probed", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [
        { id: "a", name: "A", favorite: false, latencyMs: 25 },
        { id: "b", name: "B", favorite: false, latencyMs: 50 },
      ],
    });
    await __bootstrapForTest();
    expect(testLatencyMock).not.toHaveBeenCalled();
  });

  it("does not repeat a manual check on servers:changed", async () => {
    const { dashProbeOne } = await import("./dashStore");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "a", name: "A", favorite: false, latencyMs: 0 }],
    });
    await __bootstrapForTest();
    await dashProbeOne("a");
    expect(testLatencyMock).toHaveBeenCalledWith("a");
    expect(testLatencyMock).toHaveBeenCalledTimes(1);

    // The sweep found nothing reachable, so the snapshot still reports 0.
    fireEvent("servers:changed", {});
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();

    expect(testLatencyMock).toHaveBeenCalledTimes(1);
  });

  it("does not measure new servers after subscription sync", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "a", name: "A", favorite: false, latencyMs: 20 }],
    });
    await __bootstrapForTest();
    expect(testLatencyMock).not.toHaveBeenCalled();

    // A subscription sync brings in a server nobody has probed yet.
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [
        { id: "a", name: "A", favorite: false, latencyMs: 0 },
        { id: "b", name: "B", favorite: false, latencyMs: 0 },
      ],
    });
    fireEvent("sub:synced", {});
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();

    expect(getDashState().allServers).toHaveLength(2);
    expect(testLatencyMock).not.toHaveBeenCalled();
  });

  it("patches latencyMs in allServers from probe:result payload", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [
        { id: "a", name: "A", favorite: false, latencyMs: 0 },
        { id: "b", name: "B", favorite: false, latencyMs: 0 },
      ],
    });
    await __bootstrapForTest();
    fireEvent("probe:result", {
      results: [
        { id: "a", latencyMs: 17 },
        { id: "b", latencyMs: 0, error: "timeout" },
      ],
    });
    const servers = getDashState().allServers;
    expect(servers.find((s) => s.id === "a")?.latencyMs).toBe(17);
    // server "b" had an error → latencyMs stays at 0.
    expect(servers.find((s) => s.id === "b")?.latencyMs).toBe(0);
  });
});

describe("effectiveStatus", () => {
  it("returns 'error' when idle + lastError", () => {
    const st = { status: "idle" as ChainStatus, lastError: { kind: "x", message: "y", at: 0 } } as any;
    expect(effectiveStatus(st)).toBe("error");
  });
  it("returns raw status otherwise", () => {
    const a = { status: "connecting", lastError: null } as any;
    expect(effectiveStatus(a)).toBe("connecting");
    const b = { status: "connected", lastError: { kind: "x", message: "y", at: 0 } } as any;
    expect(effectiveStatus(b)).toBe("connected");
  });
});

describe("clearLastError", () => {
  it("clears the error field", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("chain:error", { kind: "x", message: "y" });
    expect(getDashState().lastError).not.toBeNull();
    clearLastError();
    expect(getDashState().lastError).toBeNull();
  });
});

describe("dashConnect", () => {
  it("calls Connect with serverId and current mode when idle", async () => {
    getSnapshotMock.mockResolvedValue({ ...baseSnapshot, mode: "sysproxy" });
    await __bootstrapForTest();
    runConnectMock.mockResolvedValue(undefined);
    await dashConnect("server-id-1");
    expect(runConnectMock).toHaveBeenCalledWith("server-id-1", "sysproxy");
  });

  it("disconnects first when currently connected", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "old" });
    runDisconnectMock.mockImplementation(async () => {
      setTimeout(() => fireEvent("vpn:status", { status: "idle" }), 0);
    });
    runConnectMock.mockResolvedValue(undefined);
    await dashConnect("new");
    expect(runDisconnectMock).toHaveBeenCalled();
    expect(runConnectMock).toHaveBeenCalledWith("new", "tun");
  });

  it("sets lastError on Connect rejection", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    runConnectMock.mockRejectedValue(new Error("helper down"));
    await expect(dashConnect("s1")).rejects.toThrow("helper down");
    expect(getDashState().lastError?.kind).toBe("connect_failed");
  });
});

describe("cancelling a connect in progress", () => {
  it("dashDisconnect while connecting stops the chain and lands on idle without an error", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    runConnectMock.mockResolvedValue(undefined);
    await dashConnect("s1");
    fireEvent("vpn:status", { status: "connecting" });
    runDisconnectMock.mockResolvedValue(undefined);

    await dashDisconnect();

    expect(runDisconnectMock).toHaveBeenCalledTimes(1);
    expect(getDashState().status).toBe("idle");
    expect(getDashState().lastError).toBeNull();
  });

  // Disconnect must not overtake a Connect RPC that is still on the wire —
  // the late Start would bring the chain up after the user cancelled it.
  it("waits for an in-flight Connect before sending Disconnect", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    const order: string[] = [];
    let resolveConnect: () => void = () => {};
    runConnectMock.mockImplementationOnce(
      () => new Promise<void>((res) => { resolveConnect = () => { order.push("connect"); res(); }; }),
    );
    runDisconnectMock.mockImplementation(async () => { order.push("disconnect"); });

    const connecting = dashConnect("s1");
    const cancel = dashDisconnect();
    expect(getDashState().status).toBe("disconnecting");
    resolveConnect();
    await Promise.all([connecting, cancel]);

    expect(order).toEqual(["connect", "disconnect"]);
    expect(getDashState().status).toBe("idle");
  });

  it("ignores a late connecting event once the cancel has started", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    let resolveConnect: () => void = () => {};
    runConnectMock.mockImplementationOnce(() => new Promise<void>((res) => { resolveConnect = res; }));
    let resolveDisconnect: () => void = () => {};
    runDisconnectMock.mockImplementationOnce(() => new Promise<void>((res) => { resolveDisconnect = res; }));

    const connecting = dashConnect("s1");
    const cancel = dashDisconnect();
    fireEvent("vpn:status", { status: "connecting" });
    expect(getDashState().status).toBe("disconnecting");
    resolveConnect();
    await connecting;
    await vi.waitFor(() => expect(runDisconnectMock).toHaveBeenCalled());
    fireEvent("vpn:status", { status: "connecting" });
    expect(getDashState().status).toBe("disconnecting");
    resolveDisconnect();
    await cancel;
    expect(getDashState().status).toBe("idle");
  });

  it("skips the Connect of a server switch cancelled while the old chain stops", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "old" });
    let finishOldStop: () => void = () => {};
    runDisconnectMock.mockImplementationOnce(
      () => new Promise<void>((res) => { finishOldStop = res; }),
    );
    runDisconnectMock.mockResolvedValue(undefined);
    runConnectMock.mockResolvedValue(undefined);

    const switching = dashConnect("new");
    await Promise.resolve();
    const cancel = dashDisconnect();
    finishOldStop();
    fireEvent("vpn:status", { status: "idle" });
    await Promise.all([switching, cancel]);

    expect(runConnectMock).not.toHaveBeenCalled();
    expect(getDashState().status).toBe("idle");
    expect(getDashState().lastError).toBeNull();
  });
});

describe("dashConnect optimistic UI", () => {
  beforeEach(() => {
    __resetForTest();
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [
        { id: "a", name: "A", country: "", address: "h:443", transport: "tcp",
          security: "none", latencyMs: 0, origin: "manual", favorite: false,
          tags: [], uri: "" },
        { id: "b", name: "B", country: "", address: "h:443", transport: "tcp",
          security: "none", latencyMs: 0, origin: "manual", favorite: false,
          tags: [], uri: "" },
      ],
    });
  });

  it("flips currentServer immediately on dashConnect, before backend resolves", async () => {
    await __bootstrapForTest();
    // Hold Connect indefinitely so we can observe the optimistic state.
    let resolveConnect: () => void = () => {};
    runConnectMock.mockImplementationOnce(() => new Promise<void>((res) => { resolveConnect = res; }));
    const p = dashConnect("a");
    // Immediately after the call, currentServer should already be 'a' even
    // though Connect() has not resolved.
    expect(getDashState().currentServer?.id).toBe("a");
    resolveConnect();
    await p;
  });

  // The backend does emit "connecting", but only after the RPC round-trip,
  // and in sysproxy mode the chain is often up so fast that connecting and
  // connected arrive back to back. Waiting for the event leaves the button
  // showing "not connected" for the whole handshake, so the stage reads as
  // skipped. The click itself is the signal that the transition started.
  it("flips status to connecting immediately on dashConnect, before backend resolves", async () => {
    await __bootstrapForTest();
    let resolveConnect: () => void = () => {};
    runConnectMock.mockImplementationOnce(() => new Promise<void>((res) => { resolveConnect = res; }));
    const p = dashConnect("a");
    expect(getDashState().status).toBe("connecting");
    resolveConnect();
    await p;
  });

  // Otherwise the spinner is stuck forever: effectiveStatus only reports
  // "error" while status is idle, so a rejected Connect that leaves the
  // optimistic "connecting" in place hides its own failure.
  it("falls back to idle when Connect rejects so the error surfaces", async () => {
    await __bootstrapForTest();
    runConnectMock.mockRejectedValueOnce(new Error("helper down"));
    await expect(dashConnect("a")).rejects.toThrow("helper down");
    expect(getDashState().status).toBe("idle");
    expect(effectiveStatus(getDashState())).toBe("error");
  });

  it("does not setState when target equals currentServer (no-op optimistic branch)", async () => {
    await __bootstrapForTest();
    // Set currentServer to 'a' but NOT status=connected by firing connected
    // then immediately firing connecting (which preserves currentServer but
    // changes status away from "connected"). Actually onVpnStatus on the
    // dashStore only sets currentServer on the connected event; subsequent
    // events keep it. So: fire connected to set currentServer=a, then fire
    // connecting to leave status non-connected so dashConnect's idle branch
    // is taken (no Disconnect+waitForIdle).
    fireEvent("vpn:status", { status: "connected", serverId: "a", mode: "tun" });
    fireEvent("vpn:status", { status: "connecting" });
    const beforeRef = getDashState().currentServer;
    expect(beforeRef?.id).toBe("a");
    // Hold Connect indefinitely so the optimistic branch is the only thing
    // that could have mutated currentServer before the await.
    let resolveConnect: () => void = () => {};
    runConnectMock.mockImplementationOnce(() => new Promise<void>((res) => { resolveConnect = res; }));
    const p = dashConnect("a");
    // Optimistic branch should be a no-op: currentServer reference unchanged.
    expect(getDashState().currentServer).toBe(beforeRef);
    resolveConnect();
    await p;
  });
});

describe("dashDisconnect", () => {
  it("calls Disconnect", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    runDisconnectMock.mockResolvedValue(undefined);
    await dashDisconnect();
    expect(runDisconnectMock).toHaveBeenCalled();
  });

  it("flips status to disconnecting immediately, before backend resolves", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "a", mode: "tun" });
    let resolveDisconnect: () => void = () => {};
    runDisconnectMock.mockImplementationOnce(() => new Promise<void>((res) => { resolveDisconnect = res; }));
    const p = dashDisconnect();
    expect(getDashState().status).toBe("disconnecting");
    resolveDisconnect();
    await p;
  });

  it("retains error status when Disconnect rejects even after dismissing the banner", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "a", mode: "tun" });
    runDisconnectMock.mockRejectedValueOnce(new Error("helper gone"));
    await expect(dashDisconnect()).rejects.toThrow("helper gone");
    expect(getDashState().status).toBe("error");
    clearLastError();
    expect(effectiveStatus(getDashState())).toBe("error");
  });
});

describe("dashDisconnect recovery", () => {
  it("retries failed cleanup without a server and clears the error on successful idle acknowledgement", async () => {
    getSnapshotMock.mockResolvedValue({ ...baseSnapshot, status: "error" });
    await __bootstrapForTest();
    fireEvent("chain:error", { kind: "chain_crashed", message: "tunnel stopped" });
    runDisconnectMock.mockRejectedValueOnce(new Error("route cleanup failed"));
    await expect(dashDisconnect()).rejects.toThrow("route cleanup failed");
    expect(effectiveStatus(getDashState())).toBe("error");
    expect(getDashState().lastError?.kind).toBe("disconnect_failed");
    runDisconnectMock.mockImplementationOnce(async () => {
      fireEvent("vpn:status", { status: "idle" });
    });
    await dashDisconnect();
    expect(runDisconnectMock).toHaveBeenCalledTimes(2);
    expect(effectiveStatus(getDashState())).toBe("idle");
    expect(getDashState().lastError).toBeNull();
  });

  it("settles to idle when an already-stopped backend acknowledges without emitting a status", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("chain:error", { kind: "chain_crashed", message: "tunnel stopped" });
    runDisconnectMock.mockResolvedValueOnce(undefined);
    await dashDisconnect();
    expect(effectiveStatus(getDashState())).toBe("idle");
    expect(getDashState().lastError).toBeNull();
    expect(getDashState().connectedAt).toBeNull();
    expect(getDashState().endpoint).toBeNull();
  });
});

describe("dashSwitchMode", () => {
  it("just updates mode locally when idle", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    await dashSwitchMode("sysproxy");
    expect(getDashState().mode).toBe("sysproxy");
    expect(runDisconnectMock).not.toHaveBeenCalled();
    expect(runConnectMock).not.toHaveBeenCalled();
  });

  it("does Disconnect → Connect when connected", async () => {
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 0 }],
    });
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "s1" });
    runDisconnectMock.mockImplementation(async () => {
      setTimeout(() => fireEvent("vpn:status", { status: "idle" }), 0);
    });
    runConnectMock.mockResolvedValue(undefined);
    await dashSwitchMode("sysproxy");
    expect(runDisconnectMock).toHaveBeenCalled();
    expect(runConnectMock).toHaveBeenCalledWith("s1", "sysproxy");
    expect(getDashState().mode).toBe("sysproxy");
  });
});

describe("dashReconnect", () => {
  it("does Disconnect → Connect with explicit serverId+mode when connected", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "old" });
    runDisconnectMock.mockImplementation(async () => {
      setTimeout(() => fireEvent("vpn:status", { status: "idle" }), 0);
    });
    runConnectMock.mockResolvedValue(undefined);
    await dashReconnect("snap-server", "sysproxy");
    expect(runDisconnectMock).toHaveBeenCalled();
    expect(runConnectMock).toHaveBeenCalledWith("snap-server", "sysproxy");
    expect(getDashState().mode).toBe("sysproxy");
  });

  it("surfaces Connect failure via lastError after a successful Disconnect", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "old" });
    runDisconnectMock.mockImplementation(async () => {
      setTimeout(() => fireEvent("vpn:status", { status: "idle" }), 0);
    });
    runConnectMock.mockRejectedValue(new Error("helper down"));
    await expect(dashReconnect("s1", "tun")).rejects.toThrow("helper down");
    expect(getDashState().lastError?.kind).toBe("reconnect_failed");
    expect(getDashState().lastError?.message).toBe("helper down");
  });

  it("skips the Disconnect step when not currently connected", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    runConnectMock.mockResolvedValue(undefined);
    await dashReconnect("s1", "tun");
    expect(runDisconnectMock).not.toHaveBeenCalled();
    expect(runConnectMock).toHaveBeenCalledWith("s1", "tun");
  });
});

describe("dashStore — concurrency guards", () => {
  it("dashConnect coalesces concurrent re-entry (single backend Connect)", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    let resolveConnect!: () => void;
    runConnectMock.mockImplementation(() => new Promise<void>((r) => { resolveConnect = () => r(); }));
    const p1 = dashConnect("s1");
    const p2 = dashConnect("s1");  // concurrent; should not issue a second Connect
    resolveConnect();
    await Promise.all([p1, p2]);
    expect(runConnectMock).toHaveBeenCalledTimes(1);
  });

  it("dashConnect 'superseded' rejection does not poison lastError", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "old" });

    // First call's Disconnect resolves but waitForIdle is still pending.
    runDisconnectMock.mockResolvedValue(undefined);
    const p1 = dashConnect("new1");

    // Wait one tick for p1's await Disconnect to advance into waitForIdle.
    await Promise.resolve();
    await Promise.resolve();

    // Second call should be coalesced — the in-flight guard means it just
    // returns the existing promise; no superseded scenario actually fires
    // here because we now coalesce. But we still verify lastError stays null.
    const p2 = dashConnect("new2");

    // Resolve p1 by emitting idle.
    runConnectMock.mockResolvedValue(undefined);
    fireEvent("vpn:status", { status: "idle" });
    await Promise.all([p1, p2]);
    // Coalesced: only one Disconnect+Connect pair should have fired across
    // both calls. Critical regression guard: lastError must not be poisoned
    // by a "superseded" rejection from a stale waitForIdle.
    expect(runDisconnectMock).toHaveBeenCalledTimes(1);
    expect(runConnectMock).toHaveBeenCalledTimes(1);
    expect(getDashState().lastError).toBeNull();
  });

  it("bootstrap coalesces concurrent calls (single GetSnapshot)", async () => {
    let resolveSnap!: (v: any) => void;
    getSnapshotMock.mockImplementation(() => new Promise((r) => { resolveSnap = r; }));
    const p1 = __bootstrapForTest();
    const p2 = __bootstrapForTest();  // concurrent; should coalesce
    resolveSnap(baseSnapshot);
    await Promise.all([p1, p2]);
    expect(getSnapshotMock).toHaveBeenCalledTimes(1);
  });
});

describe("probeState", () => {
  beforeEach(() => {
    __resetForTest();
    getSnapshotMock.mockResolvedValue({
      status: "idle",
      mode: "tun",
      currentServer: null,
      helperState: "running",
      servers: [
        { id: "a", name: "A", country: "", address: "h:443", transport: "tcp",
          security: "none", latencyMs: 0, origin: "manual", favorite: false,
          tags: [], uri: "" },
        { id: "b", name: "B", country: "", address: "h:443", transport: "tcp",
          security: "none", latencyMs: 0, origin: "manual", favorite: false,
          tags: [], uri: "" },
      ],
    });
  });

  it("dashSetProbing marks given ids as probing", async () => {
    const { dashSetProbing } = await import("./dashStore");
    await __bootstrapForTest();
    dashSetProbing(["a", "b"]);
    const s = getDashState();
    expect(s.probeState.get("a")).toBe("probing");
    expect(s.probeState.get("b")).toBe("probing");
  });

  it("onProbeResult sets probeState to ok or error", async () => {
    await __bootstrapForTest();
    eventHandlers["probe:result"]({
      results: [
        { id: "a", latencyMs: 25 },
        { id: "b", error: "timeout" },
      ],
    });
    const s = getDashState();
    expect(s.probeState.get("a")).toBe("ok");
    expect(s.probeState.get("b")).toBe("error");
    expect(s.allServers.find((x) => x.id === "a")!.latencyMs).toBe(25);
    // 'b' had an error → latencyMs stays untouched (0).
    expect(s.allServers.find((x) => x.id === "b")!.latencyMs).toBe(0);
  });

  it("dashProbeOne sets error on TestLatency rejection", async () => {
    const { dashProbeOne } = await import("./dashStore");
    await __bootstrapForTest();
    testLatencyMock.mockRejectedValueOnce(new Error("nope"));
    await dashProbeOne("a");
    expect(getDashState().probeState.get("a")).toBe("error");
  });

  it("distinguishes a skipped measurement from an unreachable server", async () => {
    await __bootstrapForTest();
    eventHandlers["probe:result"]({
      results: [{ id: "a", unavailable: true, error: "session changed" }],
    });
    expect(getDashState().probeState.get("a")).toBe("unavailable");
  });

  it("dashProbeAll sets error for every loaded id on rejection", async () => {
    const { dashProbeAll } = await import("./dashStore");
    await __bootstrapForTest();
    testLatencyMock.mockRejectedValueOnce(new Error("nope"));
    await dashProbeAll();
    const s = getDashState();
    expect(s.probeState.get("a")).toBe("error");
    expect(s.probeState.get("b")).toBe("error");
  });
});

describe("dashStore — auto-connect on launch", () => {
  const LAST_SERVER_KEY = "itg.dashStore.lastServerId";

  it("connects the last server when autoConnect is enabled", async () => {
    runConnectMock.mockResolvedValue(undefined);
    localStorage.setItem(LAST_SERVER_KEY, "s1");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      status: "idle",
      helperState: "running",
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 10 }],
      settings: { general: { autoConnect: true } },
    });
    await __bootstrapForTest();
    expect(runConnectMock).toHaveBeenCalledWith("s1", "tun");
  });

  it("does not connect when autoConnect is disabled", async () => {
    localStorage.setItem(LAST_SERVER_KEY, "s1");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 10 }],
      settings: { general: { autoConnect: false } },
    });
    await __bootstrapForTest();
    expect(runConnectMock).not.toHaveBeenCalled();
  });

  it("does not connect when the last server is gone from the list", async () => {
    runConnectMock.mockResolvedValue(undefined);
    localStorage.setItem(LAST_SERVER_KEY, "missing");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 10 }],
      settings: { general: { autoConnect: true } },
    });
    await __bootstrapForTest();
    expect(runConnectMock).not.toHaveBeenCalled();
  });

  it("does not connect when the helper is not running", async () => {
    runConnectMock.mockResolvedValue(undefined);
    localStorage.setItem(LAST_SERVER_KEY, "s1");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      helperState: "stopped",
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 10 }],
      settings: { general: { autoConnect: true } },
    });
    await __bootstrapForTest();
    expect(runConnectMock).not.toHaveBeenCalled();
  });

  it("persists the connected server id for the next launch", async () => {
    getSnapshotMock.mockResolvedValue(baseSnapshot);
    await __bootstrapForTest();
    fireEvent("vpn:status", { status: "connected", serverId: "s7", mode: "tun" });
    expect(localStorage.getItem(LAST_SERVER_KEY)).toBe("s7");
  });

  // Closing the window to the tray destroys the renderer, so re-opening it
  // re-runs this module from scratch and its once-per-session flag resets.
  // Auto-connect is meant to fire when the app launches, not every time the
  // window comes back, so the one-shot belongs to main — which outlives the
  // window and reports the claim as already spent.
  it("does not connect when main reports the launch already used its auto-connect", async () => {
    claimAutoConnectMock.mockResolvedValue(false);
    localStorage.setItem(LAST_SERVER_KEY, "s1");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      status: "idle",
      helperState: "running",
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 10 }],
      settings: { general: { autoConnect: true } },
    });
    await __bootstrapForTest();
    await Promise.resolve();
    expect(runConnectMock).not.toHaveBeenCalled();
  });

  it("claims the launch's auto-connect exactly once", async () => {
    runConnectMock.mockResolvedValue(undefined);
    localStorage.setItem(LAST_SERVER_KEY, "s1");
    getSnapshotMock.mockResolvedValue({
      ...baseSnapshot,
      status: "idle",
      helperState: "running",
      servers: [{ id: "s1", name: "DE", favorite: false, latencyMs: 10 }],
      settings: { general: { autoConnect: true } },
    });
    await __bootstrapForTest();
    fireEvent("servers:changed", {});
    await Promise.resolve();
    await Promise.resolve();
    expect(claimAutoConnectMock).toHaveBeenCalledTimes(1);
  });
});
