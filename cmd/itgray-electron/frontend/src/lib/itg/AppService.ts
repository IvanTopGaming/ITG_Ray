// cmd/itgray-electron/frontend/wails-shim/bindings/AppService.ts
//
// Method names use the same casing the Wails-generated bindings used:
// PascalCase exported function per Go method name. They proxy to
// window.itg.app.<lowerFirst(name)> through the preload.

import { rpcResult } from "./results";

const itgApp = () => (window.itg.app ?? {}) as Record<string, (...args: unknown[]) => Promise<unknown>>;

export function GetSnapshot() {
  return rpcResult("app.getSnapshot", itgApp().getSnapshot?.());
}

export function GetPublicIP(): Promise<string | null> {
  const pending = itgApp().getPublicIP?.();
  return pending ? rpcResult("app.getPublicIP", pending) : Promise.resolve(null);
}

export function SetAutostart(enabled: boolean): Promise<boolean> {
  return (itgApp().setAutostart?.(enabled) as Promise<boolean>) ?? Promise.resolve(enabled);
}

export function GetAutostart(): Promise<boolean> {
  return (itgApp().getAutostart?.() as Promise<boolean>) ?? Promise.resolve(false);
}

// ClaimAutoConnect asks main whether this app launch may still auto-connect,
// consuming the claim. Main answers true once per launch; a renderer that was
// re-created (window closed to tray and re-opened) gets false. Falls back to
// false when the binding is missing, so a stale preload can't reconnect the
// user behind their back.
export function ClaimAutoConnect(): Promise<boolean> {
  return (itgApp().claimAutoConnect?.() as Promise<boolean>) ?? Promise.resolve(false);
}
