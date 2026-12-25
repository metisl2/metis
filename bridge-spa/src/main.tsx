import { useCallback, useEffect, useMemo, useState } from "react";
import { createRoot } from "react-dom/client";
import {
  Activity as ActivityIcon,
  ArrowDownUp,
  ArrowRight,
  ArrowUpRight,
  Cable,
  ChevronDown,
  Code2,
  Globe2,
  Link2,
  Network as NetworkIcon,
  Wallet,
} from "lucide-react";
import { Activity, MessageDetail } from "./Activity";
import { Transfer } from "./Transfer";
import { configuration, deploymentKey, type Pair } from "./config";
import { connectPair } from "./network";
import { useWallet } from "./wallet";
import { Button } from "./ui/button";
import { Modal } from "./ui/dialog";
import { description, short, useHistory, type HistoryItem } from "./shared";
import "./style.css";

type Page = "asset" | "generic" | "activity";
function App() {
  const [lang, setLang] = useState(
    () =>
      localStorage.getItem("metis.bridge.lang") ??
      (navigator.language.startsWith("zh") ? "zh" : "en"),
  );
  const t = useCallback((en: string, zh: string) => (lang === "zh" ? zh : en), [lang]);
  useEffect(() => {
    document.documentElement.lang = lang === "zh" ? "zh-CN" : "en";
    localStorage.setItem("metis.bridge.lang", lang);
  }, [lang]);
  const [pairs, setPairs] = useState<Pair[]>([]),
    [loading, setLoading] = useState(true),
    [configError, setConfigError] = useState("");
  const [chosen, setChosen] = useState(() => localStorage.getItem("metis.bridge.deployment") ?? "");
  const [page, setPage] = useState<Page>(() => {
      const tab = sessionStorage.getItem("bridge.page");
      return tab === "activity" || tab === "generic" ? tab : "asset";
    }),
    [direction, setDirection] = useState<HistoryItem["direction"]>(() =>
      sessionStorage.getItem("bridge.direction") === "m2e" ? "m2e" : "e2m",
    );
  const [detail, setDetail] = useState<HistoryItem | undefined>(
      () => JSON.parse(sessionStorage.getItem("bridge.detail") ?? "null") ?? undefined,
    ),
    [walletOpen, setWalletOpen] = useState(false),
    [walletError, setWalletError] = useState("");
  const wallet = useWallet(),
    history = useHistory();
  useEffect(() => {
    (async () => {
      const res = await fetch(new URL("bridge-config.json", document.baseURI), {
        cache: "no-store",
      });
      if (!res.ok) throw Error("bridge-config.json: " + res.status);
      const { pairs } = configuration.parse(await res.json());
      setPairs(pairs);
    })()
      .catch((e) => setConfigError(description(e, t)))
      .finally(() => setLoading(false));
  }, []);
  const pair = pairs.find((p) => deploymentKey(p) === chosen) ?? pairs[0];
  const selectedDetail = pair && detail?.deployment === deploymentKey(pair) ? detail : undefined;
  const activeDirection = selectedDetail?.direction ?? direction;
  useEffect(() => {
    sessionStorage.setItem("bridge.page", page);
    sessionStorage.setItem("bridge.direction", direction);
    sessionStorage.setItem("bridge.detail", JSON.stringify(detail ?? null));
  }, [page, direction, detail]);
  const r = useMemo(
    () => (pair ? connectPair(pair, activeDirection) : undefined),
    [pair, activeDirection],
  );
  const items = pair ? history.items.filter((i) => i.deployment === deploymentKey(pair)) : [];
  const nav = (p: Page) => {
    setPage(p);
    setDetail(undefined);
  };
  const open = (item: HistoryItem) => {
    setPage("activity");
    setDetail(item);
  };
  const save = (item: HistoryItem) => {
    history.add(item);
    if (pair && item.deployment === deploymentKey(pair)) open(item);
  };
  const connect = () => {
    setWalletError("");
    setWalletOpen(true);
  };
  return (
    <>
      <header>
        <div className="bar">
          <div className="brand">
            <span className="brand-mark" aria-hidden="true">
              <i />
              <i />
              <i />
            </span>
            <b>Metis</b>
            <span className="brand-sep" />
            Bridge
          </div>
          <div className="controls">
            <button
              className="lang"
              aria-label={t("Switch to Chinese", "Switch to English")}
              onClick={() => setLang(lang === "en" ? "zh" : "en")}
            >
              <Globe2 size={16} />
              {lang === "en" ? "中文" : "EN"}
            </button>
            <button className="wallet-btn" onClick={connect}>
              <Wallet size={17} />
              {wallet.account ? short(wallet.account) : t("Connect wallet", "连接钱包")}
            </button>
          </div>
        </div>
      </header>
      <main>
        <div className="page-head">
          <div>
            <h1>{t("Cross-chain bridge", "跨链桥")}</h1>
          </div>
          {pair && (
            <label className="pair-picker">
              <span>{t("Deployment", "部署")}</span>
              <span>
                <NetworkIcon size={15} />
                <select
                  aria-label={t("Deployment", "部署")}
                  value={deploymentKey(pair)}
                  onChange={(e) => {
                    setChosen(e.target.value);
                    localStorage.setItem("metis.bridge.deployment", e.target.value);
                    setDetail(undefined);
                  }}
                >
                  {pairs.map((p) => (
                    <option key={deploymentKey(p)} value={deploymentKey(p)}>
                      {p.name}
                    </option>
                  ))}
                </select>
                <ChevronDown size={13} />
              </span>
            </label>
          )}
        </div>
        <nav aria-label={t("Bridge navigation", "桥导航")}>
          {(
            [
              ["asset", ArrowDownUp, t("Transfer", "转账")],
              ["generic", Code2, t("Messages", "通用消息")],
              ["activity", ActivityIcon, t("Activity", "活动记录")],
            ] as const
          ).map(([p, Icon, label]) => (
            <button aria-current={page === p ? "page" : undefined} onClick={() => nav(p)} key={p}>
              <Icon size={17} />
              {label}
            </button>
          ))}
        </nav>
        {pair && r ? (
          <div className="workspace">
            <div>
              {page === "activity" ? (
                selectedDetail ? (
                  <MessageDetail
                    key={[selectedDetail.hash, selectedDetail.direction, wallet.account].join(".")}
                    pair={pair}
                    r={r}
                    item={selectedDetail}
                    t={t}
                    account={wallet.account}
                    wallet={wallet.selected}
                    connect={connect}
                    back={() => setDetail(undefined)}
                  />
                ) : (
                  <Activity pair={pair} t={t} items={items} open={open} add={save} />
                )
              ) : (
                <Transfer
                  key={[deploymentKey(pair), direction, page, wallet.account].join(".")}
                  pair={pair}
                  r={r}
                  direction={direction}
                  flip={() => setDirection((v) => (v === "e2m" ? "m2e" : "e2m"))}
                  kind={page}
                  t={t}
                  account={wallet.account}
                  wallet={wallet.selected}
                  connect={connect}
                  sent={save}
                />
              )}
            </div>
            <aside>
              <div className="route-card">
                <div className="route-heading">
                  <Link2 size={16} />
                  <h2>{t("Bridge route", "跨链路线")}</h2>
                </div>
                <div className="route-map">
                  <div className="route-point">
                    <i className={"coin " + (r.inbound ? "eth" : "metis")}>
                      {r.inbound ? "Ξ" : "M"}
                    </i>
                    <div>
                      <small>{t("SOURCE NETWORK", "源网络")}</small>
                      <b>{r.from.name}</b>
                    </div>
                  </div>
                  <div className="route-track">
                    <i />
                    <i />
                    <i />
                  </div>
                  <div className="route-point">
                    <i className={"coin " + (r.inbound ? "metis" : "eth")}>
                      {r.inbound ? "M" : "Ξ"}
                    </i>
                    <div>
                      <small>{t("DESTINATION NETWORK", "目标网络")}</small>
                      <b>{r.to.name}</b>
                    </div>
                  </div>
                </div>
                <div className="route-foot">
                  <span>{t("Delivery", "投递方式")}</span>
                  <b>
                    {r.inbound
                      ? t("Automatic or wallet", "自动投递或钱包执行")
                      : t("Execute with wallet", "用户钱包执行")}
                  </b>
                </div>
              </div>
              <div className="recent">
                <div className="recent-head">
                  <h3>{t("Recent activity", "最近活动")}</h3>
                  <button
                    aria-label={t("View activity", "查看活动")}
                    onClick={() => nav("activity")}
                  >
                    <ArrowUpRight size={17} />
                  </button>
                </div>
                {items.length ? (
                  items.slice(0, 3).map((i) => (
                    <button
                      className="history-link"
                      key={i.direction + i.hash}
                      onClick={() => open(i)}
                    >
                      {i.direction === "e2m" ? t("Deposit", "充值") : t("Withdrawal", "提现")}
                      <code>{short(i.hash)}</code>
                    </button>
                  ))
                ) : (
                  <p>{t("No transactions on this deployment yet.", "当前部署暂无本机交易。")}</p>
                )}
              </div>
            </aside>
          </div>
        ) : (
          <section className="card empty">
            <Cable size={30} />
            <h2>
              {loading
                ? t("Loading deployments…", "正在加载部署…")
                : t("No deployment connected", "尚未连接部署")}
            </h2>
            {configError ? (
              <p className="error" role="alert">
                {configError}
              </p>
            ) : (
              !loading && (
                <p>
                  {t(
                    "Start a local bridge devnet or publish your approved chain pairs in bridge-config.json.",
                    "请启动本地双链开发网，或在 bridge-config.json 中配置已批准的链对。",
                  )}
                </p>
              )
            )}
          </section>
        )}
        <footer>
          <span>Metis Bridge</span>
          {pair && (
            <span>
              {pair.l1.name}
              <ArrowRight size={12} />
              {pair.l2.name}
            </span>
          )}
        </footer>
      </main>
      {walletOpen && (
        <Modal
          title={t("Connect wallet", "连接钱包")}
          description={t("Select an installed browser wallet.", "请选择已安装的浏览器钱包。")}
          close={() => setWalletOpen(false)}
          closeLabel={t("Close", "关闭")}
        >
          {wallet.choices.length === 0 && (
            <p>
              {t(
                "Open this page in a browser with an Ethereum wallet.",
                "请在装有以太坊钱包的浏览器中打开此页。",
              )}
            </p>
          )}
          {wallet.choices.map((choice) => (
            <Button
              className="wallet-choice"
              variant="outline"
              key={choice.info.uuid}
              onClick={async () => {
                try {
                  await wallet.connect(choice);
                  setWalletOpen(false);
                } catch (e) {
                  setWalletError(description(e, t));
                }
              }}
            >
              <Wallet />
              {choice.info.name}
              <ArrowRight />
            </Button>
          ))}
          {wallet.accounts.length > 1 && (
            <label>
              {t("Active account", "当前账户")}
              <select
                value={wallet.account}
                onChange={(e) => {
                  wallet.setAccount(wallet.accounts.find((a) => a === e.target.value));
                  setWalletOpen(false);
                }}
              >
                {wallet.accounts.map((a) => (
                  <option key={a}>{a}</option>
                ))}
              </select>
            </label>
          )}
          {walletError && (
            <p className="error" role="alert">
              {walletError}
            </p>
          )}
        </Modal>
      )}
    </>
  );
}
createRoot(document.getElementById("root")!).render(<App />);
