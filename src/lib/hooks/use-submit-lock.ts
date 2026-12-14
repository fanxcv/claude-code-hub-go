import { useCallback, useRef, useState } from "react";

/**
 * 同一动作的在途互斥。
 *
 * `pending` 只驱动按钮的禁用与文案，真正的去重在 ref 上：同一 tick 内的连点
 * （React 还没来得及重渲染、`disabled` 尚未生效）也只会放行第一次，
 * 第二次直接返回 `undefined` 而不发起请求。
 */
export function useSubmitLock() {
  const inFlight = useRef(false);
  const [pending, setPending] = useState(false);

  const run = useCallback(async <T>(task: () => Promise<T>): Promise<T | undefined> => {
    if (inFlight.current) return undefined;
    inFlight.current = true;
    setPending(true);
    try {
      return await task();
    } finally {
      inFlight.current = false;
      setPending(false);
    }
  }, []);

  return { pending, run };
}
