import { useRef, useState } from "react";
import { isAddress, toFunctionSignature, type AbiFunction } from "viem";
import { functions, explorerAbi, encodeArguments } from "./abi";
import { description, type Translate } from "./shared";
import type { Network } from "./config";
import { Button } from "./ui/button";

export function Generic({
  t,
  targetNet,
  target,
  setTarget,
  data,
  dataBytes,
  setData,
  gas,
  setGas,
}: {
  t: Translate;
  targetNet: Network;
  target: string;
  setTarget: (v: string) => void;
  data: string;
  dataBytes?: bigint;
  setData: (v: string) => void;
  gas: string;
  setGas: (v: string) => void;
}) {
  const [mode, setMode] = useState<"raw" | "abi">("raw");
  const [raw, setRaw] = useState("");
  const [list, setList] = useState<AbiFunction[]>([]);
  const [selected, setSelected] = useState(0);
  const [args, setArgs] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [fetching, setFetching] = useState(false);
  const request = useRef(0);
  function invalidateLookup() {
    request.current++;
    setFetching(false);
  }
  function encode(fn: AbiFunction, fields: string[]) {
    invalidateLookup();
    try {
      setData(encodeArguments(fn, fields));
      setError("");
    } catch (e) {
      setData("");
      setError(description(e, t));
    }
  }
  function choose(entries: AbiFunction[], i: number) {
    setSelected(i);
    const fields = entries[i].inputs.map(() => "");
    setArgs(fields);
    encode(entries[i], fields);
  }
  function apply(value: string) {
    invalidateLookup();
    setRaw(value);
    try {
      const entries = functions(value);
      setList(entries);
      choose(entries, 0);
    } catch (e) {
      setError(description(e, t));
      setList([]);
      setData("");
    }
  }
  async function lookup() {
    if (!targetNet.explorerApi || !isAddress(target)) return;
    const id = ++request.current;
    setFetching(true);
    setError("");
    try {
      const result = await explorerAbi(targetNet.explorerApi, targetNet.chainId, target);
      if (id === request.current) apply(result);
    } catch (e) {
      if (id === request.current) setError(description(e, t));
    } finally {
      if (id === request.current) setFetching(false);
    }
  }
  return (
    <>
      <label>
        {t("Target contract", "目标合约")}
        <input
          value={target}
          placeholder="0x…"
          onChange={(e) => {
            invalidateLookup();
            setTarget(e.target.value);
            setRaw("");
            setList([]);
            setError("");
            if (mode === "abi") setData("");
          }}
        />
      </label>
      <div className="field-head">
        <span>
          {t("Call data", "调用数据")}
          {dataBytes !== undefined && ` · ${dataBytes} ${t("bytes", "字节")}`}
        </span>
        <div className="seg small">
          {(["raw", "abi"] as const).map((m) => (
            <button
              type="button"
              key={m}
              aria-pressed={mode === m}
              onClick={() => {
                if (m === mode) return;
                invalidateLookup();
                setMode(m);
                setError("");
                if (m === "abi") {
                  if (list[selected]) encode(list[selected], args);
                  else if (raw) apply(raw);
                  else setData("");
                } else setData(data || "0x");
              }}
            >
              {m === "raw" ? "Hex" : "ABI"}
            </button>
          ))}
        </div>
      </div>
      {mode === "raw" ? (
        <textarea
          aria-label="Calldata"
          value={data}
          onChange={(e) => setData(e.target.value)}
          placeholder="0x"
        />
      ) : (
        <>
          <label>
            {t("Contract ABI (JSON)", "合约 ABI（JSON）")}
            <textarea
              value={raw}
              placeholder='[{"type":"function",…}]'
              onChange={(e) => apply(e.target.value)}
            />
          </label>
          {targetNet.explorerApi && (
            <Button
              type="button"
              variant="outline"
              disabled={fetching || !isAddress(target)}
              onClick={lookup}
            >
              {t("Fetch verified ABI", "检索已验证 ABI")}
            </Button>
          )}
          {list.length > 0 && (
            <>
              <label>
                {t("Function", "函数")}
                <select value={selected} onChange={(e) => choose(list, Number(e.target.value))}>
                  {list.map((fn, i) => (
                    <option key={i} value={i}>
                      {toFunctionSignature(fn)}
                    </option>
                  ))}
                </select>
              </label>
              {list[selected].inputs.map((p, i) => (
                <label key={i}>
                  {p.name || "arg " + (i + 1)} · {p.type}
                  <input
                    value={args[i] ?? ""}
                    placeholder={p.type.includes("[") || p.type === "tuple" ? '["…"]' : p.type}
                    onChange={(e) => {
                      const next = args.slice();
                      next[i] = e.target.value;
                      setArgs(next);
                      encode(list[selected], next);
                    }}
                  />
                </label>
              ))}
            </>
          )}
        </>
      )}
      <label>
        {t("Target execution gas", "目标执行 gas")}
        <input inputMode="numeric" value={gas} onChange={(e) => setGas(e.target.value)} />
      </label>
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
    </>
  );
}
