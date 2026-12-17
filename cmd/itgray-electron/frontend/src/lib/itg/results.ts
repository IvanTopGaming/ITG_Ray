import type { RpcMethod, RpcResult } from "../../../../src/shared/protocol";

export function rpcResult<M extends RpcMethod>(
  method: M,
  pending: Promise<unknown> | undefined,
): Promise<RpcResult<M>> {
  if (!pending) return Promise.reject(new Error(`${method} is unavailable`));
  return pending as Promise<RpcResult<M>>;
}
