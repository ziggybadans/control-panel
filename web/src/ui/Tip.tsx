// Hover popup: a short explanation that appears next to its anchor on hover
// or keyboard focus. Rendered in a portal with fixed positioning, so it is
// never clipped by a scrolling table or card.

import { useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { createPortal } from "react-dom";

export function Tip({
  tip,
  children,
  className,
  block,
  style,
  delay = 200,
}: {
  /** The popup's content. Nothing shows when empty. */
  tip: ReactNode;
  children: ReactNode;
  className?: string;
  /** Lay the anchor out as a block (fills its cell) instead of inline. */
  block?: boolean;
  style?: CSSProperties;
  delay?: number;
}) {
  const anchor = useRef<HTMLSpanElement>(null);
  const pop = useRef<HTMLDivElement>(null);
  const timer = useRef<number | undefined>(undefined);
  const [open, setOpen] = useState(false);

  function show() {
    window.clearTimeout(timer.current);
    timer.current = window.setTimeout(() => setOpen(true), delay);
  }
  function hide() {
    window.clearTimeout(timer.current);
    setOpen(false);
  }

  // Place it below the anchor (above when there's no room), clamped to the
  // viewport. Measured after the first paint of the hidden popup.
  useLayoutEffect(() => {
    const a = anchor.current;
    const p = pop.current;
    if (!open || !a || !p) return;
    const r = a.getBoundingClientRect();
    const t = p.getBoundingClientRect();
    const gap = 6;
    let top = r.bottom + gap;
    if (top + t.height > window.innerHeight - 8 && r.top - gap - t.height > 8) {
      top = r.top - gap - t.height;
    }
    const left = Math.min(
      Math.max(8, r.left + r.width / 2 - t.width / 2),
      window.innerWidth - t.width - 8,
    );
    p.style.top = `${Math.round(top)}px`;
    p.style.left = `${Math.round(left)}px`;
    p.style.visibility = "visible";
  }, [open]);

  // A scroll moves the anchor away from a fixed popup: just close it.
  useEffect(() => {
    if (!open) return;
    const close = () => setOpen(false);
    window.addEventListener("scroll", close, true);
    window.addEventListener("resize", close);
    return () => {
      window.removeEventListener("scroll", close, true);
      window.removeEventListener("resize", close);
    };
  }, [open]);

  useEffect(() => () => window.clearTimeout(timer.current), []);

  const has = tip !== null && tip !== undefined && tip !== false && tip !== "";
  return (
    <span
      ref={anchor}
      className={`tip-anchor${block ? " block" : ""}${className ? ` ${className}` : ""}`}
      style={style}
      onMouseEnter={has ? show : undefined}
      onMouseLeave={hide}
      onFocus={has ? show : undefined}
      onBlur={hide}
      onPointerDown={hide}
    >
      {children}
      {open &&
        has &&
        createPortal(
          <div ref={pop} className="tip" role="tooltip" style={{ visibility: "hidden" }}>
            {tip}
          </div>,
          document.body,
        )}
    </span>
  );
}
