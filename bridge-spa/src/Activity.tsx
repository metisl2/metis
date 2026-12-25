import { bridgeStatus, isTerminal } from "@metisl2/sdk/bridge";
import type { RefundAnchor } from "@metisl2/sdk/refund";
import { useEffect, useState } from "react";
import { ArrowLeft, ArrowUpRight, FileInput, RefreshCw } from "lucide-react";
import {
  formatUnits,
  isHash,
  isAddressEqual,
  maxUint64,
  TransactionReceiptNotFoundError,
  type Address,
  type Hash,
} from "viem";
import {
  readMessageStatus,
  observeAttempt,
  type MessageAttempt as Attempt,
  deliveryState,
  parseBridgeReceipt,
  type BridgeTx,
  type WalletMessage,
} from "@metisl2/sdk/wallet";
import type { Pair } from "./config";
import { deploymentKey } from "./config";
import {
  inspectAsset,
  paid,
  refund,
  verifyRoute,
  verifyNetwork,
  delivery,
  type AssetMapping,
  type Route,
} from "./network";
import { Review, Row } from "./Review";
import { Button } from "./ui/button";
import type { Injected } from "./wallet";
import { description, short, type HistoryItem, type Translate } from "./shared";

export function Activity({
  pair,
  t,
  items,
  open,
  add,
}: {
  pair: Pair;
  t: Translate;
  items: HistoryItem[];
  open: (item: HistoryItem) => void;
  add: (item: HistoryItem) => void;
}) {
  const [hash, setHash] = useState(""),
    [direction, setDirection] = useState<HistoryItem["direction"]>("e2m");
  return (
    <section className="card">
      <h2>{t("Activity", "活动记录")}</h2>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (isHash(hash)) add({ deployment: deploymentKey(pair), direction, hash });
        }}
      >
        <label>
          {t("Source transaction hash", "源交易哈希")}
          <input value={hash} onChange={(e) => setHash(e.target.value.trim())} placeholder="0x…" />
        </label>
        <div className="import-line">
          <select
            aria-label={t("Source network", "源网络")}
            value={direction}
            onChange={(e) => setDirection(e.target.value as typeof direction)}
          >
            <option value="e2m">
              {pair.l1.name} → {pair.l2.name}
            </option>
            <option value="m2e">
              {pair.l2.name} → {pair.l1.name}
            </option>
          </select>
          <Button variant="outline" disabled={!isHash(hash)}>
            <FileInput />
            {t("Import", "导入")}
          </Button>
        </div>
      </form>
      <h3>{t("Saved transactions", "已保存交易")}</h3>
      {items.length === 0 && (
        <p className="hint">
          {t(
            "Transactions from this browser appear here. Import a source transaction to continue on another device.",
            "本机发出的交易会显示在此。在其他设备上可通过源交易哈希找回。",
          )}
        </p>
      )}
      {items.map((item) => (
        <button
          className="history-link"
          key={item.direction + item.hash}
          onClick={() => open(item)}
        >
          <span>{item.direction === "e2m" ? t("Deposit", "充值") : t("Withdrawal", "提现")}</span>
          <code>{short(item.hash)}</code>
          <ArrowUpRight size={16} />
        </button>
      ))}
    </section>
  );
}

type Action = {
  tx: BridgeTx;
  refundAnchor?: RefundAnchor;
  action: "execute" | "cancel" | "refund";
};
type State = {
  status:
    | "disabled"
    | "paused"
    | "target"
    | "unavailable"
    | "waiting"
    | "none"
    | "reverted"
    | "unprepared"
    | "proof"
    | "refund-proof"
    | "ready"
    | "succeeded"
    | "cancelled"
    | "paid";
  retirement?: boolean;
  action?: Action;
  info?: string;
  effect?: { chain: string; finalized: boolean; block?: Hash };
};
export function MessageDetail({
  pair,
  r,
  item,
  t,
  back,
  account,
  wallet,
  connect,
}: {
  pair: Pair;
  r: Route;
  item: HistoryItem;
  t: Translate;
  back: () => void;
  account?: Address;
  wallet?: Injected;
  connect: () => void;
}) {
  const selectionKey = ["metis.bridge.message", item.deployment, item.direction, item.hash].join(
    "/",
  );
  const [messages, setMessages] = useState<ReturnType<typeof parseBridgeReceipt>>([]);
  const [selected, setSelected] = useState<Hash | undefined>(() => {
    const value = sessionStorage.getItem(selectionKey);
    return value && isHash(value) ? value : undefined;
  });
  useEffect(() => {
    if (selected) sessionStorage.setItem(selectionKey, selected);
    else sessionStorage.removeItem(selectionKey);
  }, [selectionKey, selected]);
  const [state, setState] = useState<State>({ status: "waiting" }),
    [error, setError] = useState(""),
    [version, setVersion] = useState(0);
  const [cancel, setCancel] = useState(false),
    [floor, setFloor] = useState("0");
  const [review, setReview] = useState(false),
    [mapping, setMapping] = useState<AssetMapping>();
  function principal(
    asset: Extract<WalletMessage, { kind: "asset" }>["asset"],
    route: AssetMapping | undefined,
  ) {
    const token = pair.assets.find((a) => a.mappingCommitment === asset.mappingCommitment);
    return token && route
      ? formatUnits(asset.amount, route.decimals) + " " + token.symbol
      : asset.amount.toString() + " " + t("base units", "最小单位");
  }
  const pendingKey = [
    "metis.bridge.step",
    item.deployment,
    item.direction,
    item.hash,
    selected,
  ].join("/");

  const [attempts, setAttempts] = useState<Attempt[]>([]);
  async function effect(
    m: WalletMessage,
    status: "paid" | "succeeded" | "cancelled",
    result?: number,
  ): Promise<State> {
    const payment = status === "paid";
    const chain = payment ? r.from.name : r.to.name;
    try {
      const block = await (payment ? r.source : r.target).getBlock({ blockTag: "finalized" });
      const finalized = payment
        ? await paid(r, m.messageID, block.hash)
        : (await readMessageStatus(r, m.messageID, block.hash)) === result;
      return { status, effect: { chain, finalized, block: finalized ? block.hash : undefined } };
    } catch {
      return { status, effect: { chain, finalized: false } };
    }
  }
  const message = messages.find((m) => m.messageID === selected);
  async function resolve(m: WalletMessage, reviewedRefund?: RefundAnchor): Promise<State> {
    const { status: result, waiting, retirement } = await deliveryState(r, m);
    if (result === bridgeStatus.succeeded) return effect(m, "succeeded", result);
    if (
      result === bridgeStatus.cancelledByRecipient ||
      result === bridgeStatus.cancelledByRetirement
    ) {
      if (m.kind !== "asset") throw Error("Unexpected cancellation");
      if (await paid(r, m.messageID)) return effect(m, "paid");
      // Keep the reviewed height while its exact record remains canonical.
      const proof = reviewedRefund
        ? await refund(pair, r, m, reviewedRefund).catch(() => refund(pair, r, m))
        : await refund(pair, r, m);
      if (proof.status === "paid") return effect(m, "paid");
      const failure = await effect(m, "cancelled", result);
      if (proof.status === "eligible")
        return {
          ...failure,
          status: "ready",
          action: { action: "refund", tx: proof.transaction, refundAnchor: proof.anchor },
        };
      return { ...failure, status: "refund-proof" };
    }
    const cancelling = m.kind === "asset" && (cancel || !!retirement);
    if (waiting && (!cancelling || waiting === "unprepared")) return { status: waiting };
    try {
      if (m.kind === "generic" && (!/^\d{1,20}$/.test(floor) || BigInt(floor) > maxUint64))
        throw Error(t("Enter a valid gas floor", "请输入有效的 Gas 下限"));
      const gasFloor = m.kind === "generic" ? BigInt(floor) : 0n;
      const tx = await delivery(pair, r, m, account, gasFloor, cancelling);
      return {
        status: "ready",
        retirement,
        action: { action: cancelling ? "cancel" : "execute", tx },
      };
    } catch (e) {
      return { status: "proof", retirement, info: description(e, t) };
    }
  }
  useEffect(() => {
    let current = true,
      timer: ReturnType<typeof setTimeout>;
    async function refresh() {
      try {
        await verifyNetwork(r.source, r.from);
        const receipt = await r.source.getTransactionReceipt({ hash: item.hash });
        if (
          (await r.source.getBlock({ blockNumber: receipt.blockNumber })).hash !== receipt.blockHash
        ) {
          if (current) {
            setMessages([]);
            setState({ status: "waiting" });
            setReview(false);
          }
          return;
        }
        const parsed =
          receipt.status === "success"
            ? parseBridgeReceipt(receipt, r.from.outbox, {
                direction: item.direction,
                domain: r.from.instance.domain,
              })
            : [];
        if (!current) return;
        setMessages(parsed);
        const m = parsed.find((m) => m.messageID === selected) ?? parsed[0];
        if (m?.messageID !== selected) {
          setMapping(undefined);
          setSelected(m?.messageID);
          setReview(false);
          setState({ status: "waiting" });
          return;
        }
        let value: State;
        if (receipt.status !== "success") value = { status: "reverted" };
        else if (!m) value = { status: "none" };
        else {
          await verifyNetwork(r.target, r.to);
          value = await resolve(m);
        }
        if (!current) return;
        setState(value);
        if (!value.action) setReview(false);
        setError("");
        if (m?.kind === "asset") {
          // A receipt remains readable without metadata. Signing requires both Registries.
          const route = await inspectAsset(r, m.asset).catch(() => undefined);
          if (current) setMapping(route);
        }
      } catch (e) {
        if (!current) return;
        setReview(false);
        if (e instanceof TransactionReceiptNotFoundError) {
          setMessages([]);
          setState({ status: "waiting" });
          setError("");
        } else {
          setError(description(e, t));
          setState({ status: "unavailable" });
        }
      } finally {
        if (current) timer = setTimeout(refresh, 8000);
      }
    }
    refresh();
    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [r, item.hash, selected, version, t, account, cancel, floor]);
  useEffect(() => {
    let current = true;
    let timer: ReturnType<typeof setTimeout>;
    async function checkAttempt(saved: Attempt): Promise<Attempt> {
      const refund = saved.action === "refund";
      const network = refund ? r.from : r.to;
      const client = refund ? r.source : r.target;
      try {
        await verifyNetwork(client, network);
      } catch {
        return { hash: saved.hash, sender: saved.sender, action: saved.action, status: "unknown" };
      }
      return observeAttempt(client, network.dispatcher, r.from.outbox, message, saved);
    }

    async function track() {
      const raw = localStorage.getItem(pendingKey);
      if (!raw) {
        setAttempts([]);
        return;
      }
      const saved = JSON.parse(raw) as Attempt[];
      const updated = await Promise.all(saved.map(checkAttempt));
      if (!current || localStorage.getItem(pendingKey) !== raw) return;
      setAttempts(updated);
      const value = JSON.stringify(updated);
      if (value !== raw) {
        localStorage.setItem(pendingKey, value);
        setVersion((v) => v + 1);
      } else timer = setTimeout(track, 8000);
    }
    track();
    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [pendingKey, r, version, message?.messageID]);
  const labels = {
    unavailable: t("Status temporarily unavailable", "暂时无法查询状态"),
    disabled: t("This message is disabled", "该消息已禁用"),
    paused: t("Destination delivery is paused", "目标链已暂停投递"),
    target: t("Waiting for executable target code", "等待目标合约代码就绪"),
    waiting: t("Awaiting source receipt", "等待源链回执"),
    none: t("No bridge message in this transaction", "该交易没有本桥消息"),
    reverted: t("Source transaction reverted", "源交易已回滚"),
    unprepared: t("Destination route is unprepared", "目标链接收路径尚未准备"),
    proof: t("Delivery proof or simulation unavailable", "投递证明或模拟暂不可用"),
    "refund-proof": t("Waiting for a refund proof", "等待退款证明"),
    ready: t("Ready for wallet confirmation", "可在钱包确认"),
    succeeded: t("Delivered successfully", "目标链已成功执行"),
    cancelled: t("Asset transfer cancelled", "资产转账已取消"),
    paid: t("Principal refunded", "本金已退回"),
  };
  const actionLabel = (a: Action["action"]) =>
    a === "execute"
      ? t("Execute on " + r.to.name, "在 " + r.to.name + " 执行")
      : a === "cancel"
        ? t("Cancel transfer", "取消转账")
        : t("Refund principal", "退回本金");
  const retirementNotice = t(
    "This route has retired. Anyone may cancel this transfer. Refund the principal on the source chain once the proof is available.",
    "该通道已退役，任何人都可取消这笔转账。证明可用后可在源链退回本金。",
  );
  const canCancel =
    message?.kind === "asset" &&
    account &&
    isAddressEqual(message.asset.recipient, account) &&
    !state.retirement &&
    ["ready", "disabled", "paused", "proof"].includes(state.status) &&
    state.action?.action !== "refund";
  const effects = {
    executed: t("Delivered by this transaction", "本次交易执行成功"),
    cancelledByRecipient: t("Cancelled by the recipient", "收款人已取消"),
    cancelledByRetirement: t("Cancelled after retirement", "已按退役规则取消"),
    refunded: t("Refunded by this transaction", "本次交易已退回本金"),
    reverted: t("Transaction reverted", "本次交易已回滚"),
    skipped: t("No matching effect in this transaction", "本次交易未产生匹配的业务事件"),
  };
  const resultLabels = {
    [bridgeStatus.none]: t("Pending", "待处理"),
    [bridgeStatus.succeeded]: t("Succeeded", "已成功"),
    [bridgeStatus.cancelledByRecipient]: t("Recipient cancellation", "收款人取消"),
    [bridgeStatus.cancelledByRetirement]: t("Retirement cancellation", "退役取消"),
    [bridgeStatus.disabled]: t("Disabled", "已禁用"),
  };

  const attemptRows = (attempt: Attempt) => (
    <>
      <Row
        label={
          attempt.status === "reverted"
            ? t("Reverted transaction", "已回滚交易")
            : attempt.status === "replaced"
              ? t("Transaction no longer canonical", "交易已不在当前链上")
              : attempt.status === "missing"
                ? t("Transaction not found", "未查询到交易")
                : attempt.status === "included"
                  ? t("Included transaction", "已打包交易")
                  : t("Submitted transaction", "已提交交易")
        }
      >
        {attempt.hash}
      </Row>
      {attempt.effect && <Row label={t("This attempt", "本次交易")}>{effects[attempt.effect]}</Row>}
      {attempt.blockResult !== undefined && (
        <Row label={t("Result at end of block", "区块末执行结果")}>
          {resultLabels[attempt.blockResult]}
        </Row>
      )}
      {attempt.blockDebit !== undefined && (
        <Row label={t("Principal at end of block", "区块末本金状态")}>
          {attempt.blockDebit === 2
            ? t("Refund paid", "已退款")
            : attempt.blockDebit === 1
              ? t("Debit recorded", "已扣款")
              : t("No recorded debit", "未扣款")}
        </Row>
      )}
      <Row label={t("Sender", "发送账户")}>{attempt.sender}</Row>
      {attempt.blockHash && (
        <Row label={t("Last inclusion block", "最近一次打包区块")}>
          {attempt.blockNumber} · {attempt.blockHash}
        </Row>
      )}
    </>
  );
  const isRefund = state.action?.action === "refund";
  return (
    <section className="card detail">
      <button className="text-btn" onClick={back}>
        <ArrowLeft size={16} />
        {t("Activity", "活动记录")}
      </button>
      <h2>{t("Message details", "消息详情")}</h2>
      <div className="status-line">
        <span className="dot" />
        {labels[state.status]}
        <button aria-label={t("Refresh", "刷新")} onClick={() => setVersion((v) => v + 1)}>
          <RefreshCw size={16} />
        </button>
      </div>
      {state.retirement && <p>{retirementNotice}</p>}
      {(state.status === "refund-proof" || isRefund) && (
        <p>{t("Asset transfer cancelled", "资产转账已取消")}</p>
      )}
      {state.effect && (
        <Row label={state.effect.chain}>
          {state.effect.finalized
            ? t("Finalized", "已最终确定")
            : t("Finality unconfirmed", "尚未确认最终性")}
          {state.effect.block && <code>{state.effect.block}</code>}
        </Row>
      )}
      <Row label={t("Route", "路线")}>
        {r.from.name} → {r.to.name}
      </Row>
      <Row label={t("Source transaction", "源交易")}>{item.hash}</Row>
      {messages.length > 1 && (
        <label>
          {t("Select message", "选择消息")}
          <select
            value={selected}
            onChange={(e) => {
              setReview(false);
              setMapping(undefined);
              setState({ status: "waiting" });
              setCancel(false);
              setFloor("0");
              setSelected(e.target.value as Hash);
            }}
          >
            {messages.map((m) => (
              <option key={m.messageID} value={m.messageID}>
                #{String(m.sourceNonce)} · {short(m.messageID)}
              </option>
            ))}
          </select>
        </label>
      )}
      {message && (
        <>
          <Row label={t("Message ID", "消息 ID")}>{message.messageID}</Row>
          <Row label={t("Source nonce", "源链 nonce")}>{String(message.sourceNonce)}</Row>
          <Row label={t("Service fee paid on source", "源链已付服务费")}>
            {formatUnits(message.feeAmount, 18)} {r.symbol}
          </Row>
          <Row label={t("Fee version", "费率版本")}>{String(message.feeVersion)}</Row>
          {message.kind === "asset" ? (
            <>
              <Row label={t("Principal", "本金")}>{principal(message.asset, mapping)}</Row>
              <Row label={t("Mapping commitment", "映射承诺")}>
                {message.asset.mappingCommitment}
              </Row>
              {mapping?.legacyToken && (
                <Row label={t("Original Metis token", "Metis 原代币合约")}>
                  {mapping.legacyToken}
                </Row>
              )}
              <Row label={t("Recipient", "收款人")}>{message.asset.recipient}</Row>
              <Row label={t("Refund address", "退款地址")}>{message.asset.refundRecipient}</Row>
            </>
          ) : (
            <>
              <Row label={t("Target contract", "目标合约")}>{message.generic.target}</Row>
              <Row label={t("Original target gas", "原始目标 Gas")}>
                {String(message.generic.targetGas)}
              </Row>
              {state.status !== "succeeded" && (
                <label>
                  {t("Gas floor for this attempt", "本次执行 Gas 下限")}
                  <input
                    inputMode="numeric"
                    value={floor}
                    onChange={(e) => {
                      setReview(false);
                      setState({ status: "waiting" });
                      setFloor(e.target.value);
                    }}
                  />
                </label>
              )}
              <details>
                <summary>Calldata</summary>
                <code>{message.generic.data}</code>
              </details>
            </>
          )}
        </>
      )}
      {state.info && (
        <details>
          <summary>{t("Proof status", "证明状态")}</summary>
          <code>{state.info}</code>
        </details>
      )}
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
      {attempts.map((attempt, i) =>
        i === 0 || attempt.status === "pending" || attempt.status === "unknown" ? (
          <div key={attempt.hash}>{attemptRows(attempt)}</div>
        ) : (
          <details key={attempt.hash}>
            <summary>
              {t("Previous transaction", "此前交易")} · {actionLabel(attempt.action)}
            </summary>
            {attemptRows(attempt)}
          </details>
        ),
      )}
      {canCancel && (
        <Button
          variant="outline"
          onClick={() => {
            setReview(false);
            setState({ status: "waiting" });
            setCancel(!cancel);
          }}
        >
          {cancel ? t("Back to delivery", "返回投递") : t("Review cancellation", "查看取消交易")}
        </Button>
      )}
      {state.retirement && !account && (
        <Button onClick={connect}>{t("Connect wallet to cancel", "连接钱包以取消")}</Button>
      )}
      {state.action &&
        !attempts.some(
          (attempt) =>
            (attempt.action === "refund") === isRefund &&
            ["pending", "unknown"].includes(attempt.status),
        ) && (
          <Button className="primary" onClick={() => (account ? setReview(true) : connect())}>
            {account ? actionLabel(state.action.action) : t("Connect wallet", "连接钱包")}
            <ArrowUpRight />
          </Button>
        )}
      {review && state.action && message && wallet && account && (
        <Review
          t={t}
          account={account}
          provider={wallet.provider}
          net={isRefund ? r.from : r.to}
          client={isRefund ? r.source : r.target}
          symbol={(isRefund ? r.inbound : !r.inbound) ? "ETH" : "METIS"}
          close={() => setReview(false)}
          prepare={async (reviewed) => {
            await verifyRoute(r);
            const receipt = await r.source.getTransactionReceipt({ hash: item.hash });
            const m = parseBridgeReceipt(receipt, r.from.outbox, {
              direction: item.direction,
              domain: r.from.instance.domain,
            }).find((m) => m.messageID === selected);
            if (
              !m ||
              receipt.status !== "success" ||
              (await r.source.getBlock({ blockNumber: receipt.blockNumber })).hash !==
                receipt.blockHash
            )
              throw Error("Source message unavailable");
            const latest = await resolve(m, reviewed?.refundAnchor);
            if (!latest.action || latest.action.action !== state.action?.action)
              throw Error(
                t("State changed. Refresh message details.", "状态已变更，请刷新消息详情。"),
              );
            const action = latest.action.action;
            const checked = m.kind === "asset" ? await inspectAsset(r, m.asset) : undefined;
            return {
              mapping: checked,
              transaction: latest.action.tx,
              beforeSend: async () => {
                // Proof discovery and estimation can span several destination blocks.
                if (action === "refund") {
                  if (!(await paid(r, m.messageID))) return;
                } else {
                  const now = await deliveryState(r, m);
                  if (
                    !isTerminal(now.status) &&
                    (action === "cancel"
                      ? m.kind === "asset" &&
                        (now.retirement || isAddressEqual(account, m.asset.recipient))
                      : !now.waiting && !now.retirement)
                  )
                    return;
                }
                setVersion((v) => v + 1);
                throw Error(
                  t("State changed. Refresh message details.", "状态已变更，请刷新消息详情。"),
                );
              },
              refundAnchor: latest.action.refundAnchor,
              action: latest.action.action,
              summary: (
                <>
                  <Row label={t("Action", "操作")}>{actionLabel(latest.action.action)}</Row>
                  {action === "cancel" && m.kind === "asset" && (
                    <>
                      <p>
                        {state.retirement
                          ? retirementNotice
                          : t(
                              "Delivery may win the race. If cancellation succeeds, only the principal is refundable.",
                              "执行可能先于取消完成。取消成功后仅可退回本金。",
                            )}
                      </p>
                      <Row label={t("Refund address", "退款地址")}>{m.asset.refundRecipient}</Row>
                    </>
                  )}
                  {action === "refund" && m.kind === "asset" && (
                    <Row label={t("Refund address", "退款地址")}>{m.asset.refundRecipient}</Row>
                  )}
                  {m.kind === "asset" && (
                    <Row label={t("Principal", "本金")}>{principal(m.asset, checked)}</Row>
                  )}
                  {m.kind === "generic" && (
                    <>
                      <Row label={t("Target gas", "原始目标 Gas")}>
                        {String(m.generic.targetGas)}
                      </Row>
                      <Row label={t("Gas floor", "Gas 下限")}>{floor}</Row>
                      <Row label={t("Forwarded gas", "实际转发 Gas")}>
                        {String(
                          BigInt(floor) > m.generic.targetGas ? BigInt(floor) : m.generic.targetGas,
                        )}
                      </Row>
                    </>
                  )}
                  {latest.action.action === "execute" && m.kind === "generic" && (
                    <p>
                      {t(
                        "This transaction commits only if the target call succeeds. A mined revert still costs gas.",
                        "仅在目标调用成功时提交投递结果。交易上链后若回滚，仍会消耗 Gas。",
                      )}
                    </p>
                  )}
                </>
              ),
            };
          }}
          submitted={(hash, action) => {
            const submitted = { hash, action, sender: account, status: "pending" } as Attempt;
            const previous = JSON.parse(localStorage.getItem(pendingKey) ?? "[]") as Attempt[];
            const next = [submitted, ...previous.filter((item) => item.hash !== hash)];
            localStorage.setItem(pendingKey, JSON.stringify(next));
            setAttempts(next);
            setVersion((v) => v + 1);
            setReview(false);
          }}
        />
      )}
    </section>
  );
}
