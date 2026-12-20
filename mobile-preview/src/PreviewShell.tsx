import React, { useEffect, useState } from "react";
import { setLanguage, useLocale } from "@/features/i18n";
import {
  dismissPreviewAlert,
  dismissPreviewToast,
  getPreviewAlert,
  getPreviewToast,
  subscribePreviewFeedback,
} from "./shims/previewFeedback";

interface PreviewShellProps {
  profileName?: string | null;
  children: React.ReactNode;
}

function readInitialFrameMode(): boolean {
  if (typeof window === "undefined") return true;
  const params = new URLSearchParams(window.location.search);
  return params.get("frame") !== "0";
}

export function PreviewShell({ profileName, children }: PreviewShellProps) {
  const locale = useLocale();
  const [framed, setFramed] = useState<boolean>(readInitialFrameMode);
  const [alertReq, setAlertReq] = useState(() => getPreviewAlert());
  const [toastReq, setToastReq] = useState(() => getPreviewToast());

  useEffect(() => {
    return subscribePreviewFeedback(() => {
      setAlertReq(getPreviewAlert());
      setToastReq(getPreviewToast());
    });
  }, []);

  const badgeText = profileName
    ? `${profileName} · Read-Only`
    : "Read-Only Preview";

  return (
    <div className={`preview-shell${framed ? "" : " preview-full"}`}>
      <header className="preview-toolbar">
        <div className="preview-toolbar-left">
          <span className="preview-pill">{badgeText}</span>
        </div>
        <div className="preview-toolbar-right">
          <button
            type="button"
            className="preview-toolbar-btn preview-frame-toggle"
            aria-pressed={framed}
            onClick={() => setFramed((v) => !v)}
          >
            {framed ? "390×844" : "Full"}
          </button>
          <button
            type="button"
            className="preview-toolbar-btn"
            aria-pressed={locale === "ko"}
            onClick={() => setLanguage("ko")}
          >
            KO
          </button>
          <button
            type="button"
            className="preview-toolbar-btn"
            aria-pressed={locale === "en"}
            onClick={() => setLanguage("en")}
          >
            EN
          </button>
          <form method="POST" action="/mobile-preview/__logout" style={{ margin: 0 }}>
            <button type="submit" className="preview-toolbar-btn">
              Sign out
            </button>
          </form>
        </div>
      </header>

      <div className="preview-stage">
        <div className="preview-device" data-preview-frame={framed ? "mobile" : "full"}>
          <div className="preview-app-mount">{children}</div>

          {toastReq ? (
            <div
              role="status"
              onClick={dismissPreviewToast}
              style={{
                position: "absolute",
                left: 16,
                right: 16,
                bottom: 84,
                padding: "10px 14px",
                borderRadius: 12,
                background: "rgba(15, 23, 42, 0.94)",
                color: "#F8FAFC",
                fontSize: 12,
                fontWeight: 700,
                lineHeight: "17px",
                textAlign: "center",
                border: "1px solid rgba(210, 255, 31, 0.45)",
                boxShadow: "0 10px 28px rgba(15, 23, 42, 0.25)",
                zIndex: 120,
                cursor: "pointer",
              }}
            >
              {toastReq.message}
            </div>
          ) : null}

          {alertReq ? (
            <div
              role="dialog"
              aria-modal="true"
              style={{
                position: "absolute",
                inset: 0,
                background: "rgba(15, 23, 42, 0.55)",
                display: "flex",
                alignItems: "center",
                justifyContent: "center",
                padding: 20,
                zIndex: 150,
              }}
            >
              <div
                style={{
                  width: "100%",
                  maxWidth: 320,
                  background: "#FFFFFF",
                  borderRadius: 16,
                  border: "1px solid #CBD5E1",
                  padding: 18,
                  boxShadow: "0 20px 48px rgba(15, 23, 42, 0.28)",
                }}
              >
                <div
                  style={{
                    fontSize: 15,
                    fontWeight: 800,
                    color: "#0F172A",
                    marginBottom: alertReq.message ? 8 : 14,
                  }}
                >
                  {alertReq.title}
                </div>
                {alertReq.message ? (
                  <div
                    style={{
                      fontSize: 13,
                      lineHeight: "19px",
                      color: "#475569",
                      whiteSpace: "pre-wrap",
                      marginBottom: 16,
                    }}
                  >
                    {alertReq.message}
                  </div>
                ) : null}
                <div
                  style={{
                    display: "flex",
                    justifyContent: "flex-end",
                    gap: 8,
                    flexWrap: "wrap",
                  }}
                >
                  {alertReq.buttons.map((btn, idx) => (
                    <button
                      key={`${btn.text || "ok"}-${idx}`}
                      type="button"
                      onClick={() => dismissPreviewAlert(btn)}
                      style={{
                        appearance: "none",
                        border: "1px solid #CBD5E1",
                        borderRadius: 10,
                        padding: "8px 14px",
                        fontSize: 13,
                        fontWeight: 700,
                        cursor: "pointer",
                        background:
                          btn.style === "destructive"
                            ? "#DC2626"
                            : btn.style === "cancel"
                              ? "#F1F5F9"
                              : "#0F172A",
                        color:
                          btn.style === "cancel"
                            ? "#334155"
                            : "#FFFFFF",
                      }}
                    >
                      {btn.text || "OK"}
                    </button>
                  ))}
                </div>
              </div>
            </div>
          ) : null}
        </div>
      </div>
    </div>
  );
}
