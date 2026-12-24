import { useEffect, useState } from "react";
import { ArrowRight, Check, ChevronDown, Repeat2 } from "lucide-react";
import {
  formatEther,
  getAddress,
  isAddress,
  isHex,
  parseUnits,
  type Address,
  type Hash,
} from "viem";
import {
  prepareAssetSend,
  prepareGenericSend,
  readSendingPaused,
  readGenericLimits,
  GenericLimitExceeded,
  type GenericLimits,
  type Direction,
} from "@metisl2/sdk/wallet";
import { deploymentKey, type Pair } from "./config";
import { inspectAsset, targetCaller, verifyRoute, type Route } from "./network";
import { Review, Row, type Step } from "./Review";
import { Generic } from "./Generic";
import { Button } from "./ui/button";
import type { Injected } from "./wallet";
import { description, short, type HistoryItem, type Translate } from "./shared";

function parseAmount(input: string, decimals: number) {
  if (!/^\d+(\.\d+)?$/.test(input) || (input.split(".")[1]?.length ?? 0) > decimals)
    throw Error("Invalid amount or token precision");
  const value = parseUnits(input, decimals);
  if (value <= 0n) throw Error("Amount must be positive");
  return value;
}
export function Transfer({
  pair,
  r,
  direction,
  flip,
  kind,
  t,
  wallet,
  account,
  connect,
  sent,
}: {
  pair: Pair;
  r: Route;
  direction: Direction;
  flip: () => void;
  kind: "asset" | "generic";
  t: Translate;
  wallet?: Injected;
  account?: Address;
  connect: () => void;
  sent: (item: HistoryItem) => void;
}) {
  const draftPrefix = ["metis.bridge.draft", deploymentKey(pair), direction, kind, ""].join("/");
  const key = draftPrefix + (account ?? "");
  const [draft, setDraft] = useState((): Record<string, string> => {
    const entered = JSON.parse(sessionStorage.getItem(draftPrefix) ?? "{}");
    if (!account) return entered;
    const saved = JSON.parse(localStorage.getItem(key) ?? "{}");
    // Retain the exact allowance step across reconnects. Otherwise adopt what the user just entered.
    return !saved.approval && Object.keys(entered).length ? entered : saved;
  });
  function field(name: string, value: string) {
    setDraft((d) => ({ ...d, [name]: value }));
    if (name !== "approval") setApproved(false);
  }
  useEffect(() => {
    if (account) {
      localStorage.setItem(key, JSON.stringify(draft));
      sessionStorage.removeItem(draftPrefix);
    } else sessionStorage.setItem(draftPrefix, JSON.stringify(draft));
  }, [draft, key, account, draftPrefix]);
  const amount = draft.amount ?? "",
    recipient = draft.recipient ?? "",
    data = draft.data ?? "0x";
  const asset = pair.assets.find((a) => a.mappingCommitment === draft.asset) ?? pair.assets[0];
  const [review, setReview] = useState(false),
    [error, setError] = useState("");
  const [approved, setApproved] = useState(false);
  const [check, setCheck] = useState<Awaited<ReturnType<typeof inspectAsset>>>();
  const [limits, setLimits] = useState<GenericLimits>();
  const [quote, setQuote] = useState<{ fee: bigint } | { error: string }>();
  const budget = /^\d+$/.test(draft.gas ?? "") ? BigInt(draft.gas) : undefined;
  const target = draft.target && isAddress(draft.target) ? getAddress(draft.target) : undefined;
  const targetError = t("Check the target address or its checksum.", "请核对目标地址或其校验和。");
  const bytes = isHex(data) && data.length % 2 === 0 ? BigInt((data.length - 2) / 2) : undefined;
  const overGas = limits && budget !== undefined && budget > limits.maxTargetGas;
  const overData = limits && bytes !== undefined && bytes > limits.maxDataBytes;
  const [loading, setLoading] = useState(true);
  const [refresh, setRefresh] = useState(0);
  useEffect(() => {
    let current = true;
    setCheck(undefined);
    setLimits(undefined);
    setError("");
    setLoading(true);
    (async () => {
      await verifyRoute(r);
      if (kind === "asset") {
        if (!asset) throw Error(t("No configured assets", "尚未配置资产"));
        const value = await inspectAsset(r, asset);
        if (current) setCheck(value);
      } else {
        const head = await r.source.getBlock();
        const value = await readGenericLimits(r.source, r.from.outbox, head.hash);
        if (current) setLimits(value);
      }
    })()
      .catch((e) => {
        if (current) setError(description(e, t));
      })
      .finally(() => {
        if (current) setLoading(false);
      });
    return () => {
      current = false;
    };
  }, [asset, pair, r, kind, refresh]);
  useEffect(() => {
    setQuote(undefined);
    if (
      kind !== "generic" ||
      !target ||
      !isHex(data) ||
      data.length % 2 ||
      loading ||
      !limits ||
      budget === undefined
    )
      return;
    let current = true;
    const timer = setTimeout(() => {
      prepareGenericSend(r.source, {
        outbox: r.from.outbox,
        target,
        data,
        domain: r.from.instance.domain,
        targetGas: budget,
      })
        .then(({ fee, domain, maxTargetGas, maxDataBytes }) => {
          if (!current) return;
          if (domain !== r.from.instance.domain) throw Error("Unapproved source domain");
          setLimits({ maxTargetGas, maxDataBytes });
          setQuote({ fee });
        })
        .catch((cause) => {
          if (!current) return;
          if (cause instanceof GenericLimitExceeded) setLimits(cause.limits);
          else setQuote({ error: description(cause, t) });
        });
    }, 200);
    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [kind, r, target, data, budget, loading, refresh, t]);
  useEffect(() => {
    if (!draft.approval) return;
    let current = true;
    r.source
      .waitForTransactionReceipt({ hash: draft.approval as Hash, timeout: 120000 })
      .then((receipt) => {
        if (!current) return;
        if (receipt.status !== "success") setError(t("Approval reverted", "授权交易已回滚"));
        else setApproved(true);
        field("approval", "");
      })
      .catch((e) => {
        if (current) setError(description(e, t));
      });
    return () => {
      current = false;
    };
  }, [draft.approval, r, refresh]);
  async function build(): Promise<Step> {
    if (!account) throw Error(t("Connect a wallet", "请连接钱包"));
    await verifyRoute(r);
    let step: Step, domain: Hash;
    if (kind === "asset") {
      const mapping = await inspectAsset(r, asset);
      const value = parseAmount(amount, mapping.decimals);
      const payee = getAddress(recipient || account);
      const refundRecipient = getAddress(draft.refundRecipient || account);
      const result = await prepareAssetSend(r.source, {
        direction,
        outbox: r.from.outbox,
        registry: r.from.registry,
        escrow: pair.escrow,
        account,
        mappingCommitment: asset.mappingCommitment,
        domain: r.from.instance.domain,
        amount: value,
        recipient: payee,
        refundRecipient,
      });
      if (
        result.mappingCommitment !== mapping.commitment ||
        result.legacyToken !== mapping.legacyToken
      )
        throw Error("Mapping commitment changed");
      domain = result.domain;
      step = {
        action: result.approval ? "approve" : "send",
        transaction: result.approval ?? result.transaction,
        approvalFor: result.approval ? result.transaction : undefined,
        summary: (
          <>
            <Row label={t("Action", "操作")}>
              {result.approval
                ? t("Approve exact amount", "授权本次金额")
                : r.inbound
                  ? t("Deposit", "充值")
                  : t("Withdraw", "提现")}
            </Row>
            <Row label={t("Principal", "本金")}>
              {amount} {asset.symbol}
            </Row>
            {mapping.legacyToken && (
              <Row label={t("Original Metis token", "Metis 原代币合约")}>{mapping.legacyToken}</Row>
            )}
            {result.approval && (
              <Row label={t("Allowance spender", "授权对象")}>{result.spender}</Row>
            )}
            <Row label={t("Recipient", "收款人")}>{payee}</Row>
            <Row label={t("Refund address", "退款地址")}>{refundRecipient}</Row>
            <Row
              label={
                result.approval
                  ? t("Service fee for later send", "后续发送服务费")
                  : t("Bridge service fee", "桥服务费")
              }
            >
              {formatEther(result.fee)} {r.symbol}
            </Row>
          </>
        ),
      };
    } else {
      if (!target) throw Error(targetError);
      if (!isHex(data) || data.length % 2 || budget === undefined)
        throw Error(t("Check calldata and target gas", "请核对调用数据与目标 gas"));
      const result = await prepareGenericSend(r.source, {
        outbox: r.from.outbox,
        target,
        data,
        domain: r.from.instance.domain,
        targetGas: budget,
      });
      domain = result.domain;
      const caller = await targetCaller(r, domain, account);
      step = {
        action: "send",
        transaction: result.transaction,
        summary: (
          <>
            <p>
              {t(
                "This call remains authorized indefinitely. Anyone can retry with more gas. You cannot cancel it or recover the service fee.",
                "消息授权长期有效，任何人都可提高 Gas 重试。无法主动取消，服务费不退。",
              )}
            </p>
            <Row label={t("Target contract", "目标合约")}>{target}</Row>
            <Row label={t("Destination caller", "目标链调用者")}>{caller}</Row>
            <Row label={t("Target call value", "目标调用金额")}>0</Row>
            <Row label={t("Target execution gas", "目标执行 gas")}>{draft.gas}</Row>
            <Row label={t("Calldata bytes", "调用数据字节数")}>{bytes?.toString()}</Row>
            <Row label="Calldata">
              <code>{data}</code>
            </Row>
            <Row label={t("Bridge service fee", "桥服务费")}>
              {formatEther(result.fee)} {r.symbol}
            </Row>
          </>
        ),
      };
    }
    if (r.from.instance.domain !== domain) throw Error("Unapproved source domain");
    if (!r.inbound) {
      step.summary = (
        <>
          {step.summary}
          <Row label={t("Ethereum execution fee", "Ethereum 执行费")}>
            {t(
              "Paid separately in ETH. Quoted when the proof is ready.",
              "证明就绪后单独报价，以 ETH 支付。",
            )}
          </Row>
        </>
      );
    }
    step.beforeSend = async () => {
      const { hash } = await r.source.getBlock();
      if (await readSendingPaused(r.source, r.from.outbox, hash))
        throw Error("Bridge sending is paused");
    };
    return step;
  }
  return (
    <section className="card transfer">
      <div className="card-head">
        <h2>
          {kind === "asset" ? t("Transfer assets", "资产转账") : t("Contract message", "合约消息")}
        </h2>
        <div className="seg">
          {["e2m", "m2e"].map((d) => (
            <button
              key={d}
              aria-pressed={d === direction}
              onClick={() => {
                if (d !== direction) flip();
              }}
            >
              {d === "e2m" ? t("Deposit", "充值") : t("Withdraw", "提现")}
            </button>
          ))}
        </div>
      </div>
      <div className="network-strip">
        <div>
          <small>{t("From", "转出网络")}</small>
          <b>
            <i className={"coin " + (r.inbound ? "eth" : "metis")}>{r.inbound ? "Ξ" : "M"}</i>
            {r.from.name}
          </b>
        </div>
        <button className="swap" onClick={flip} aria-label={t("Reverse direction", "交换方向")}>
          <Repeat2 size={17} />
        </button>
        <div>
          <small>{t("To", "转入网络")}</small>
          <b>
            <i className={"coin " + (r.inbound ? "metis" : "eth")}>{r.inbound ? "M" : "Ξ"}</i>
            {r.to.name}
          </b>
        </div>
      </div>
      {kind === "asset" ? (
        <>
          <label className="amount-label">
            {t("Amount", "金额")}
            <span className="amount-box">
              <input
                inputMode="decimal"
                aria-label={t("Amount", "金额")}
                value={amount}
                onChange={(e) => field("amount", e.target.value)}
                placeholder="0.00"
              />
              <span className="asset-select">
                <select
                  aria-label={t("Asset", "资产")}
                  value={asset ? asset.mappingCommitment : ""}
                  onChange={(e) => field("asset", e.target.value)}
                >
                  {pair.assets.map((a) => (
                    <option key={a.mappingCommitment} value={a.mappingCommitment}>
                      {pair.assets.some((b) => b !== a && b.symbol === a.symbol)
                        ? `${a.symbol} · ${short(a.mappingCommitment)}`
                        : a.symbol}
                    </option>
                  ))}
                </select>
                <ChevronDown size={14} />
              </span>
            </span>
          </label>
          {check?.legacyToken && check.commitment === asset?.mappingCommitment && (
            <p className="hint">
              {t("Original Metis token", "Metis 原代币合约")} <code>{check.legacyToken}</code>
            </p>
          )}
          <label>
            {t("Destination recipient", "目标链收款人")}
            <input
              autoComplete="off"
              spellCheck={false}
              placeholder={account ?? t("Connected wallet address", "已连接钱包地址")}
              value={recipient}
              onChange={(e) => field("recipient", e.target.value)}
            />
          </label>
          <label>
            {t("Refund address on source chain", "源链退款地址")}
            <input
              type="text"
              placeholder={account ?? "0x…"}
              value={draft.refundRecipient ?? ""}
              onChange={(e) => field("refundRecipient", e.target.value)}
            />
          </label>
        </>
      ) : (
        <>
          <Generic
            t={t}
            targetNet={r.to}
            target={draft.target ?? ""}
            setTarget={(v) => field("target", v)}
            data={data}
            dataBytes={bytes}
            setData={(v) => field("data", v)}
            gas={draft.gas ?? ""}
            setGas={(v) => field("gas", v)}
          />
          {draft.target && !target && (
            <p className="error" role="alert">
              {targetError}
            </p>
          )}
          {limits && (
            <p className="hint">
              {t("Source Outbox maximum", "源 Outbox 上限")} · {limits.maxTargetGas.toString()} gas
              · {limits.maxDataBytes.toString()} {t("bytes", "字节")}{" "}
              <button type="button" disabled={loading} onClick={() => setRefresh((n) => n + 1)}>
                {t("Refresh quote", "刷新报价")}
              </button>
            </p>
          )}
          {overData && (
            <p className="error" role="alert">
              {t("Calldata exceeds the source Outbox maximum.", "调用数据超出源 Outbox 上限。")}
            </p>
          )}
          {overGas && (
            <p className="error" role="alert">
              {t(
                "Target execution gas exceeds the source Outbox maximum.",
                "目标执行 gas 超出源 Outbox 上限。",
              )}
            </p>
          )}
          {!overData &&
            !overGas &&
            quote &&
            ("fee" in quote ? (
              <p className="hint">
                {t("Quoted service fee", "预计桥服务费")} · {formatEther(quote.fee)} {r.symbol}
              </p>
            ) : (
              <p className="error" role="alert">
                {quote.error}
              </p>
            ))}
        </>
      )}
      {!r.inbound && (
        <p className="hint">
          {t(
            "You pay ETH gas to execute this withdrawal on Ethereum.",
            "在 Ethereum 上执行提现时须支付 ETH gas。",
          )}
        </p>
      )}
      {error && (
        <p role="alert" className="error">
          {error} <button onClick={() => setRefresh((n) => n + 1)}>{t("Retry", "重试")}</button>
        </p>
      )}
      {approved && (
        <p className="notice">
          <Check size={16} />
          {t(
            "Allowance confirmed. Review the transfer to continue.",
            "授权已确认，请核对转账并继续。",
          )}
        </p>
      )}
      <Button
        className="primary"
        disabled={
          !!account &&
          (loading ||
            !!draft.approval ||
            (kind === "asset"
              ? !check || !amount
              : !target ||
                !limits ||
                bytes === undefined ||
                budget === undefined ||
                overGas ||
                overData))
        }
        onClick={() => (account ? setReview(true) : connect())}
      >
        {draft.approval
          ? t("Waiting for approval receipt…", "等待授权回执…")
          : !account
            ? t("Connect wallet", "连接钱包")
            : t("Review transaction", "核对交易")}
        <ArrowRight />
      </Button>
      {review && account && wallet && (
        <Review
          t={t}
          account={account}
          provider={wallet.provider}
          client={r.source}
          net={r.from}
          symbol={r.symbol}
          prepare={build}
          close={() => {
            setReview(false);
            setRefresh((n) => n + 1);
          }}
          submitted={(hash, action) => {
            setReview(false);
            if (action === "approve") {
              const next = { ...draft, approval: hash };
              localStorage.setItem(key, JSON.stringify(next));
              setDraft(next);
            } else sent({ deployment: deploymentKey(pair), direction, hash });
          }}
        />
      )}
    </section>
  );
}
