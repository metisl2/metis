import { useState } from "react";
import { BaseError, isHash, toFunctionSelector, type Hash } from "viem";
import type { Direction } from "@metisl2/sdk/wallet";
export type Translate = (english: string, chinese: string) => string;
export const short = (value: string) => value.slice(0, 7) + "…" + value.slice(-5);
export function description(err: unknown, t: Translate) {
  if (err instanceof BaseError) {
    const raw = err.walk(
      (e) => typeof e === "object" && e !== null && "data" in e && typeof e.data === "string",
    );
    if (raw && "data" in raw) {
      if (raw.data === toFunctionSelector("GenericTargetFailed()"))
        return t(
          "The target call would fail. This delivery can be retried.",
          "目标调用预计失败，消息仍可重试。",
        );
      if (raw.data === toFunctionSelector("GenericNotDelivered()"))
        return t(
          "The message is waiting or already terminal. Refresh its status.",
          "消息正在等待或已到达终态，请刷新状态。",
        );
    }
  }
  const reason =
    err && typeof err === "object" && "shortMessage" in err
      ? String(err.shortMessage)
      : err instanceof Error
        ? err.message
        : String(err);
  if (
    (err && typeof err === "object" && "code" in err && err.code === 4001) ||
    /user rejected|user denied/i.test(reason)
  )
    return t(reason, "用户已取消钱包请求。");
  if (reason === "Bridge sending is paused") return t(reason, "源链已暂停发送");
  if (/insufficient funds/i.test(reason)) return t(reason, "钱包余额不足，请检查本金及网络费。");
  if (/wallet account or network changed/i.test(reason))
    return t(reason, "钱包账户或网络已变更，请重新核对。");
  return t(reason, "操作未完成 · " + reason);
}
export interface HistoryItem {
  deployment: string;
  direction: Direction;
  hash: Hash;
}
const historyKey = "metis.bridge.history";
function readHistory(): HistoryItem[] {
  const items: unknown = JSON.parse(localStorage.getItem(historyKey) ?? "[]");
  if (!Array.isArray(items)) throw Error("Invalid saved history");
  return items.filter(
    (item) =>
      item &&
      typeof item.deployment === "string" &&
      ["e2m", "m2e"].includes(item.direction) &&
      isHash(item.hash),
  );
}
export function useHistory() {
  const [items, setItems] = useState(readHistory);
  function add(item: HistoryItem) {
    const next = [
      item,
      ...readHistory().filter(
        (prev) =>
          prev.deployment !== item.deployment ||
          prev.direction !== item.direction ||
          prev.hash !== item.hash,
      ),
    ];
    localStorage.setItem(historyKey, JSON.stringify(next));
    setItems(next);
  }
  return { items, add };
}
