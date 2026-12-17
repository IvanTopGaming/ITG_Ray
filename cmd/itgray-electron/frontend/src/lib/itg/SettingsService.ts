// cmd/itgray-electron/frontend/wails-shim/bindings/SettingsService.ts
import { rpcResult } from "./results";

const svc = () => (window.itg.settings ?? {}) as Record<string, (...args: unknown[]) => Promise<unknown>>;

export function Get() {
  return rpcResult("settings.get", svc().get?.());
}

export function Update(section: string, patch: Record<string, unknown>): Promise<unknown> {
  return svc().update?.(section, patch) ?? Promise.resolve(null);
}
