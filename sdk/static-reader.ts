// Limits one proof construction, including all alternate evidence and history pages.
export class StaticReader {
  private requests: number;
  private bytes: number;
  private readonly signal: AbortSignal;
  private readonly envelopes = new Map<string, Uint8Array>();

  constructor(limits: { requests?: number; bytes?: number; signal?: AbortSignal } = {}) {
    this.requests = limits.requests ?? 4096;
    this.bytes = limits.bytes ?? 32 * 1024 * 1024;
    this.signal = limits.signal ?? AbortSignal.timeout(60_000);
    for (const value of [this.requests, this.bytes]) {
      if (!Number.isSafeInteger(value) || value < 1) throw Error("invalid static read budget");
    }
  }

  // The same immutable position can be covered by several roots. Each
  // candidate still checks the source identity and its own membership proof.
  async envelope(
    origin: URL,
    path: string,
    limit: number,
    validate: (raw: Uint8Array) => void,
  ): Promise<Uint8Array> {
    this.signal.throwIfAborted();
    const key = origin.href + "/" + path;
    const cached = this.envelopes.get(key);
    const bytes = cached ?? (await this.read(origin, path, limit));
    if (bytes.length > limit) throw Error("oversized static object");
    validate(bytes);
    if (!cached) this.envelopes.set(key, bytes);
    return bytes;
  }

  async read(origin: URL, path: string, limit: number): Promise<Uint8Array> {
    this.signal.throwIfAborted();
    if (this.requests <= 0 || this.bytes <= 0) throw Error("static read budget exhausted");
    this.requests--;
    const url = new URL(origin);
    url.pathname = url.pathname.replace(/\/$/, "") + "/" + path;
    const res = await fetch(url, { signal: this.signal });
    if (!res.ok || !res.body) {
      await res.body?.cancel();
      throw Error(`unavailable static object ${path}`);
    }
    const stream = res.body.getReader(),
      parts: Uint8Array[] = [];
    let size = 0;
    for (;;) {
      const { value, done } = await stream.read();
      if (done) break;
      size += value.length;
      this.bytes -= value.length;
      if (size > limit || this.bytes < 0) {
        await stream.cancel();
        throw Error("oversized static object or exhausted read budget");
      }
      parts.push(value);
    }
    const result = new Uint8Array(size);
    let offset = 0;
    for (const part of parts) {
      result.set(part, offset);
      offset += part.length;
    }
    return result;
  }
}
