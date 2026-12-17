// cmd/itgray-electron/frontend/wails-shim/bindings/ServersService.ts
import { rpcResult } from "./results";

const svc = () => (window.itg.servers ?? {}) as Record<string, (...args: unknown[]) => Promise<unknown>>;

export function List() { return rpcResult("servers.list", svc().list?.() ?? Promise.resolve([])); }
export function Add(uri: string, name: string): Promise<unknown> { return svc().add?.({ uri, name }) ?? Promise.resolve(null); }
export function Edit(id: string, uri: string, name: string) {
  return rpcResult("servers.edit", svc().edit?.({ id, uri, name }));
}
export function Remove(id: string): Promise<unknown> { return svc().remove?.({ id }) ?? Promise.resolve(null); }
export function ToggleFavorite(id: string): Promise<unknown> { return svc().toggleFavorite?.({ id }) ?? Promise.resolve(null); }
export function TestLatency(id: string): Promise<unknown> { return svc().testLatency?.({ id }) ?? Promise.resolve(null); }
