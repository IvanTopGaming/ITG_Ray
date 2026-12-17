import { afterEach, describe, expect, it, vi } from "vitest";
import { GetPublicIP, GetSnapshot } from "./AppService";
import { List as ListServers } from "./ServersService";
import { Get as GetSettings } from "./SettingsService";
import { Add, Edit, List as ListSubscriptions } from "./SubsService";

describe("bridge results without a matching preload method", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("reports unavailable records before consumers try to read their fields", async () => {
    vi.stubGlobal("itg", { app: {} });
    await expect(GetSnapshot()).rejects.toThrow("app.getSnapshot");
    await expect(GetSettings()).rejects.toThrow("settings.get");
    await expect(Add("https://example.org/sub")).rejects.toThrow("subs.add");
    await expect(Edit("sub", "https://example.org/sub")).rejects.toThrow("subs.edit");
  });

  it("preserves empty list and missing IP fallbacks", async () => {
    vi.stubGlobal("itg", { app: {} });
    await expect(GetPublicIP()).resolves.toBeNull();
    await expect(ListServers()).resolves.toEqual([]);
    await expect(ListSubscriptions()).resolves.toEqual([]);
  });
});
