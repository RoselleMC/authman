import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Icon } from "./Icon";
import { IconButton } from "./IconButton";
import { cx } from "../utils/cx";
import { useI18n } from "../i18n/I18nProvider";

// Kept in sync with the ui-toast-exit duration in animations.css.
const TOAST_EXIT_MS = 200;

export type ToastTone = "info" | "success" | "warning" | "danger";

interface Toast {
  id: number;
  tone: ToastTone;
  title: string;
  msg?: string;
}

interface PushArgs {
  tone?: ToastTone;
  title: string;
  msg?: string;
  duration?: number;
}

interface ToastContextValue {
  push: (args: PushArgs) => void;
  /** Backwards-compat: tone shorthand methods. */
  show: (tone: ToastTone, message: string) => void;
  info: (message: string) => void;
  success: (message: string) => void;
  warning: (message: string) => void;
  danger: (message: string) => void;
}

const ToastContext = createContext<ToastContextValue | null>(null);

let counter = 0;

const TONE_ICON = { info: "info", success: "check", warning: "alert", danger: "alert" } as const;

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toasts, setToasts] = useState<Toast[]>([]);
  const [leaving, setLeaving] = useState<number[]>([]);
  const removeTimers = useRef<Map<number, ReturnType<typeof setTimeout>>>(new Map());
  const { t } = useI18n();

  const remove = useCallback((id: number) => {
    const timer = removeTimers.current.get(id);
    if (timer) {
      clearTimeout(timer);
      removeTimers.current.delete(id);
    }
    setToasts((list) => list.filter((toast) => toast.id !== id));
    setLeaving((list) => list.filter((leavingId) => leavingId !== id));
  }, []);

  // Play the exit animation, then unmount — unless motion is reduced, in which
  // case the element is removed immediately (matching the Dialog behaviour).
  const dismiss = useCallback(
    (id: number) => {
      const reduce = typeof window !== "undefined" && window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
      if (reduce) {
        remove(id);
        return;
      }
      if (removeTimers.current.has(id)) return; // already leaving
      setLeaving((list) => (list.includes(id) ? list : [...list, id]));
      removeTimers.current.set(id, setTimeout(() => remove(id), TOAST_EXIT_MS));
    },
    [remove],
  );

  useEffect(() => {
    const timers = removeTimers.current;
    return () => {
      timers.forEach((timer) => clearTimeout(timer));
      timers.clear();
    };
  }, []);

  const push = useCallback(
    (args: PushArgs) => {
      counter += 1;
      const id = counter;
      const tone = args.tone ?? "info";
      setToasts((list) => [...list, { id, tone, title: t(args.title, args.title), msg: args.msg ? t(args.msg, args.msg) : undefined }]);
      window.setTimeout(() => dismiss(id), args.duration ?? 3600);
    },
    [dismiss, t],
  );

  const value = useMemo<ToastContextValue>(
    () => ({
      push,
      show: (tone, message) => push({ tone, title: message }),
      info: (message) => push({ tone: "info", title: message }),
      success: (message) => push({ tone: "success", title: message }),
      warning: (message) => push({ tone: "warning", title: message }),
      danger: (message) => push({ tone: "danger", title: message }),
    }),
    [push],
  );

  return (
    <ToastContext.Provider value={value}>
      {children}
      <div className="toast-region" aria-live="polite" data-testid="toast-region">
        {toasts.map((toast) => (
          <div key={toast.id} className={cx("toast", toast.tone && `toast--${toast.tone}`, leaving.includes(toast.id) && "is-leaving")} data-testid={`toast-${toast.tone}`}>
            <Icon
              name={TONE_ICON[toast.tone]}
              size={16}
              style={{ marginTop: 1, color: `var(--color-${toast.tone === "success" ? "success" : toast.tone})` }}
            />
            <div style={{ flex: 1 }}>
              <p className="toast__title">{toast.title}</p>
              {toast.msg ? <p className="toast__msg">{toast.msg}</p> : null}
            </div>
            <IconButton
              name="close"
              size={14}
              label={t("common.dismiss")}
              onClick={() => dismiss(toast.id)}
              style={{ width: 26, height: 26 }}
            />
          </div>
        ))}
      </div>
    </ToastContext.Provider>
  );
}

export function useToast(): ToastContextValue {
  const ctx = useContext(ToastContext);
  if (!ctx) throw new Error("useToast must be used inside ToastProvider");
  return ctx;
}
