// cmd/itgray-electron/frontend/wails-shim/bindings/SubsService.ts
import { rpcResult } from "./results";

const svc = () => (window.itg.subs ?? {}) as Record<string, (...args: unknown[]) => Promise<unknown>>;

export function List() { return rpcResult("subs.list", svc().list?.() ?? Promise.resolve([])); }
export function Add(url: string, userAgent = "") { return rpcResult("subs.add", svc().add?.({ url, userAgent })); }
export function Edit(id: string, url: string, userAgent = "") { return rpcResult("subs.edit", svc().edit?.({ id, url, userAgent })); }
export function Remove(id: string): Promise<unknown> { return svc().remove?.({ id }) ?? Promise.resolve(null); }
export function SyncOne(id: string): Promise<unknown> { return svc().syncOne?.({ id }) ?? Promise.resolve(null); }
export function SyncAll(): Promise<unknown> { return svc().syncAll?.() ?? Promise.resolve(null); }
export function CancelSync(id: string): Promise<unknown> { return svc().cancelSync?.({ id }) ?? Promise.resolve(null); }
export function CancelAll(): Promise<unknown> { return svc().cancelAll?.() ?? Promise.resolve(null); }
