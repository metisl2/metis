import type { RefundAnchor } from "@metisl2/sdk/refund";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { formatEther, isAddressEqual, type Address, type EIP1193Provider, type Hash } from "viem";
import { ArrowUpRight, LoaderCircle } from "lucide-react";
import { estimateWalletTransaction, type BridgeTx } from "@metisl2/sdk/wallet";
import { verifyNetwork, type AssetMapping, type Route } from "./network";
import type { Network } from "./config";
import { sendChecked, switchNetwork } from "./wallet";
import { Modal } from "./ui/dialog";
import { Button } from "./ui/button";
import { description, type Translate } from "./shared";

export type Step = {
  transaction: BridgeTx;
  beforeSend?: () => Promise<void>;
  approvalFor?: BridgeTx;
  mapping?: AssetMapping;
  refundAnchor?: RefundAnchor;
  action: string;
  summary: ReactNode;
};
type Priced = Step & { fees: Awaited<ReturnType<typeof estimateWalletTransaction>> };
export function Review({
  t,
  account,
  provider,
  net,
  client,
  symbol,
  prepare,
  submitted,
  close,
}: {
  t: Translate;
  account: Address;
  provider: EIP1193Provider;
  net: Network;
  client: Route["source"];
  symbol: string;
  prepare: (reviewed?: Step) => Promise<Step>;
  submitted: (hash: Hash, action: string) => void;
  close: () => void;
}) {
  const [step, setStep] = useState<Priced>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [ready, setReady] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const active = useRef(true);
  const makeStep = async (reviewed?: Step) => {
    await verifyNetwork(client, net);
    const next = await prepare(reviewed);
    const fees = await estimateWalletTransaction(
      client,
      net.chainId,
      symbol === "METIS",
      account,
      next.transaction,
    );
    const balance = await client.getBalance({ address: account });
    if (balance < next.transaction.value + fees.execution + fees.da)
      throw Error(t("Insufficient balance for value and fees", "余额不足以支付本金与费用"));
    return { ...next, fees };
  };
  useEffect(() => {
    active.current = true;
    let current = true;
    setError("");
    setReady(false);
    makeStep()
      .then((result) => {
        if (current) {
          setStep(result);
          setReady(true);
        }
      })
      .catch((e) => {
        if (current) setError(description(e, t));
      });
    return () => {
      current = false;
      active.current = false;
    };
  }, [attempt]);
  async function sign() {
    if (!step || busy) return;
    setBusy(true);
    setError("");
    try {
      await switchNetwork(provider, net, symbol);
      const next = await makeStep(step).catch((cause) => {
        if (active.current) {
          setReady(false);
          setStep(undefined);
        }
        throw cause;
      });
      if (!active.current) return;
      const checkState = async () => {
        await next.beforeSend?.();
        if (!active.current) throw Error("Review closed");
      };
      if (
        next.mapping?.commitment !== step.mapping?.commitment ||
        next.mapping?.legacyToken !== step.mapping?.legacyToken ||
        next.mapping?.decimals !== step.mapping?.decimals ||
        next.action !== step.action ||
        next.approvalFor?.to !== step.approvalFor?.to ||
        next.approvalFor?.data !== step.approvalFor?.data ||
        next.approvalFor?.value !== step.approvalFor?.value ||
        next.transaction.data !== step.transaction.data ||
        next.transaction.value !== step.transaction.value ||
        !isAddressEqual(next.transaction.to, step.transaction.to) ||
        next.fees.gas !== step.fees.gas ||
        next.fees.execution !== step.fees.execution ||
        next.fees.da !== step.fees.da
      ) {
        // A lower estimate can also mean the destination stopped accepting delivery.
        await checkState();
        setStep(next);
        setError(
          t("Quote changed. Review the updated transaction.", "报价已变更，请核对更新后的交易。"),
        );
        return;
      }
      const hash = await sendChecked(
        provider,
        net,
        account,
        next.transaction,
        next.fees,
        checkState,
      );
      submitted(hash, next.action);
    } catch (e) {
      setError(description(e, t));
    } finally {
      if (active.current) setBusy(false);
    }
  }
  return (
    <Modal
      title={t("Review transaction", "确认交易")}
      description={net.name + " · " + account}
      close={() => {
        if (!busy) close();
      }}
      closeLabel={t("Close", "关闭")}
    >
      {step && (
        <>
          <div className="review-lines">
            {step.summary}
            {step.mapping?.legacyToken && (
              <Row label={t("Original Metis token", "Metis 原代币合约")}>
                {step.mapping.legacyToken}
              </Row>
            )}
            {step.mapping && (
              <Row label={t("Mapping commitment", "映射承诺")}>{step.mapping.commitment}</Row>
            )}
            <Row label={t("Transaction value", "交易附带金额")}>
              {formatEther(step.transaction.value)} {symbol}
            </Row>
            <Row label={t("Transaction gas limit", "交易 Gas 上限")}>{String(step.fees.gas)}</Row>
            <Row label={t("Execution fee budget", "执行费预算")}>
              {formatEther(step.fees.execution)} {symbol}
            </Row>
            {symbol === "METIS" && (
              <Row label={t("Estimated DA fee", "预计 DA 费")}>
                {formatEther(step.fees.da)} METIS
              </Row>
            )}
          </div>
          <details>
            <summary>{t("Transaction data", "交易数据")}</summary>
            <code>
              {step.transaction.to}
              <br />
              {step.transaction.data}
            </code>
          </details>
        </>
      )}
      {error && (
        <p role="alert" className="error">
          {error}
        </p>
      )}
      {!ready && !error ? (
        <p className="working">
          <LoaderCircle className="spin" />
          {t("Simulating transaction…", "正在模拟交易…")}
        </p>
      ) : (
        <Button
          className="primary"
          disabled={busy}
          onClick={ready ? sign : () => setAttempt((n) => n + 1)}
        >
          {busy
            ? t("Waiting for wallet…", "等待钱包确认…")
            : ready
              ? t("Confirm in wallet", "在钱包中确认")
              : t("Retry simulation", "重新模拟")}
          <ArrowUpRight />
        </Button>
      )}
    </Modal>
  );
}
export function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="row">
      <span>{label}</span>
      <strong>{children}</strong>
    </div>
  );
}
