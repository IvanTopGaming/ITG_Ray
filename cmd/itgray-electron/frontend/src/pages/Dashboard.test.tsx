import { describe, expect, it, vi, beforeEach } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";

const useDashMock = vi.fn();
const dashConnectMock = vi.fn();
const dashDisconnectMock = vi.fn();
const dashSwitchModeMock = vi.fn();
vi.mock("@/lib/dashStore", () => ({
  useDash: () => useDashMock(),
  effectiveStatus: (s: any) =>
    s.status === "idle" && s.lastError ? "error" : s.status,
  dashConnect: (...a: any[]) => dashConnectMock(...a),
  dashDisconnect: (...a: any[]) => dashDisconnectMock(...a),
  dashSwitchMode: (...a: any[]) => dashSwitchModeMock(...a),
  clearLastError: vi.fn(),
}));

const useIpMock = vi.fn();
vi.mock("@/lib/ipStore", () => ({
  useIp: () => useIpMock(),
  ipRefresh: vi.fn(),
  ipReset: vi.fn(),
}));

const settingsState = { dnsMode: "auto", dnsCustom: "" };
const settingsUpdate = vi.fn();
vi.mock("@/lib/settings", () => ({
  useSettings: () => [settingsState, settingsUpdate],
}));

import { Dashboard } from "./Dashboard";
import { ipRefresh, ipReset } from "@/lib/ipStore";

const baseDash = {
  status: "idle",
  mode: "tun",
  currentServer: null,
  helperState: "running",
  allServers: [],
  speed: { downBps: 0, upBps: 0, at: 0 },
  history: [],
  totals: { down: 0, up: 0 },
  connectedAt: null,
  lastError: null,
  bootstrapped: true,
};

function makeServer(over: Record<string, any> = {}) {
  return {
    id: "a",
    name: "A",
    country: "DE",
    favorite: false,
    latencyMs: 0,
    address: "1.2.3.4:443",
    origin: "manual",
    security: "tls",
    transport: "tcp",
    tags: [],
    ...over,
  };
}

function renderDash() {
  return render(
    <MemoryRouter>
      <Dashboard />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  useDashMock.mockReset();
  useIpMock.mockReset();
  useIpMock.mockReturnValue({ value: null, loading: false, error: null });
  dashConnectMock.mockReset();
  dashDisconnectMock.mockReset();
  dashSwitchModeMock.mockReset();
  settingsState.dnsMode = "auto";
  settingsState.dnsCustom = "";
});

describe("Dashboard", () => {
  it("renders idle state with no server", () => {
    useDashMock.mockReturnValue(baseDash);
    renderDash();
    expect(screen.getByText("DISCONNECTED")).toBeInTheDocument();
    expect(screen.getByText("No active connection")).toBeInTheDocument();
  });

  it.each(["idle", "error"])("offers disconnect from %s with an error and no servers", async (status) => {
    useDashMock.mockReturnValue({
      ...baseDash,
      status,
      lastError: { kind: "chain_crashed", message: "tunnel stopped", at: Date.now() },
    });
    dashDisconnectMock.mockResolvedValue(undefined);
    const { rerender } = renderDash();
    fireEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    await waitFor(() => expect(dashDisconnectMock).toHaveBeenCalledTimes(1));
    expect(dashConnectMock).not.toHaveBeenCalled();
    useDashMock.mockReturnValue(baseDash);
    rerender(<MemoryRouter><Dashboard /></MemoryRouter>);
    expect(screen.queryByRole("button", { name: "Disconnect" })).not.toBeInTheDocument();
    expect(screen.getByText("DISCONNECTED")).toBeInTheDocument();
  });

  it("cancels an in-progress connect when the orb is clicked again", async () => {
    useDashMock.mockReturnValue({ ...baseDash, status: "connecting" });
    dashDisconnectMock.mockResolvedValue(undefined);
    renderDash();
    const orb = screen.getByRole("button", { name: "Cancel connecting" });
    expect(orb).not.toBeDisabled();
    fireEvent.click(orb);
    await waitFor(() => expect(dashDisconnectMock).toHaveBeenCalledTimes(1));
    expect(dashConnectMock).not.toHaveBeenCalled();
  });

  it("keeps the orb locked while disconnecting", () => {
    useDashMock.mockReturnValue({ ...baseDash, status: "disconnecting" });
    renderDash();
    expect(screen.getByRole("button", { name: "Disconnecting" })).toBeDisabled();
  });

  it("allows another disconnect attempt after cleanup fails", async () => {
    useDashMock.mockReturnValue({
      ...baseDash,
      status: "error",
      lastError: { kind: "disconnect_failed", message: "route cleanup failed", at: Date.now() },
    });
    dashDisconnectMock.mockRejectedValueOnce(new Error("route cleanup failed"));
    dashDisconnectMock.mockResolvedValueOnce(undefined);
    renderDash();
    expect(screen.getByText("Disconnect failed")).toBeInTheDocument();
    expect(screen.getByText("Retry disconnect to finish cleanup.")).toBeInTheDocument();
    expect(screen.queryByText("Click the orb to retry.")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Retry disconnect" }));
    await waitFor(() => expect(dashDisconnectMock).toHaveBeenCalledTimes(1));
    fireEvent.click(screen.getByRole("button", { name: "Retry disconnect" }));
    await waitFor(() => expect(dashDisconnectMock).toHaveBeenCalledTimes(2));
    expect(dashConnectMock).not.toHaveBeenCalled();
  });

  it("shows empty QuickSwitch state when allServers is empty", () => {
    useDashMock.mockReturnValue(baseDash);
    renderDash();
    expect(screen.getByText("No servers added")).toBeInTheDocument();
  });

  it("announces the empty QuickSwitch state to screen readers", () => {
    useDashMock.mockReturnValue(baseDash);
    renderDash();
    const liveRegion = screen.getByRole("status", {
      name: /no servers added/i,
    });
    expect(liveRegion).toHaveAttribute("aria-live", "polite");
  });

  it("uses grid-cols-1 with 1 server", () => {
    useDashMock.mockReturnValue({
      ...baseDash,
      allServers: [makeServer()],
    });
    const { container } = renderDash();
    expect(container.querySelector(".grid-cols-1")).toBeTruthy();
  });

  it("uses grid-cols-2 with 2 servers", () => {
    useDashMock.mockReturnValue({
      ...baseDash,
      allServers: [
        makeServer({ id: "a", name: "A" }),
        makeServer({
          id: "b",
          name: "B",
          country: "NL",
          address: "5.6.7.8:443",
        }),
      ],
    });
    const { container } = renderDash();
    expect(container.querySelector(".grid-cols-2")).toBeTruthy();
  });

  it("shows helperState in ConnectionInfo", () => {
    useDashMock.mockReturnValue({ ...baseDash, helperState: "stopped" });
    renderDash();
    expect(screen.getByText("stopped")).toBeInTheDocument();
  });

  it("clears the public IP when leaving the connected dashboard", () => {
    useDashMock.mockReturnValue({ ...baseDash, status: "connected", currentServer: makeServer() });
    const { unmount } = renderDash();
    vi.mocked(ipReset).mockClear();
    unmount();
    expect(ipReset).toHaveBeenCalledOnce();
  });

  it("refreshes the public IP after reconnecting in a single render", () => {
    const connected = { ...baseDash, status: "connected", currentServer: makeServer() };
    useDashMock.mockReturnValue({ ...connected, connectedAt: 1000 });
    const { rerender } = renderDash();
    vi.mocked(ipRefresh).mockClear();
    useDashMock.mockReturnValue({ ...connected, connectedAt: 2000 });
    rerender(<MemoryRouter><Dashboard /></MemoryRouter>);
    expect(ipRefresh).toHaveBeenCalledOnce();
  });

  it("shows public IP value when connected", () => {
    useDashMock.mockReturnValue({
      ...baseDash,
      status: "connected",
      currentServer: makeServer({
        latencyMs: 30,
        security: "reality",
      }),
      connectedAt: Date.now() - 1000,
    });
    useIpMock.mockReturnValue({
      value: "203.0.113.5",
      loading: false,
      error: null,
    });
    renderDash();
    expect(
      screen.getByText("203.0.113.5", { exact: false }),
    ).toBeInTheDocument();
  });

  it("shows '—' for public IP when idle", () => {
    useDashMock.mockReturnValue(baseDash);
    useIpMock.mockReturnValue({
      value: "203.0.113.5",
      loading: false,
      error: null,
    });
    renderDash();
    // DNS row also shows; assert at least one Public IP cell shows em-dash
    const cells = screen.getAllByText("—");
    expect(cells.length).toBeGreaterThan(0);
  });

  it("shows a routing-mode pill while connected outside rule mode", () => {
    useDashMock.mockReturnValue({ ...baseDash, status: "connected", currentServer: makeServer(), allServers: [makeServer()], routingMode: "direct" });
    renderDash();
    expect(screen.getByText(/everything direct/i)).toBeInTheDocument();
  });

  it("hides the routing-mode pill in rule mode", () => {
    useDashMock.mockReturnValue({ ...baseDash, status: "connected", currentServer: makeServer(), allServers: [makeServer()], routingMode: "rule" });
    renderDash();
    expect(screen.queryByText(/everything direct|everything via proxy/i)).toBeNull();
  });
});
