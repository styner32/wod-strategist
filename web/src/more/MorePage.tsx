import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { historyApi } from "../api/history";
import { useAuth } from "../auth/useAuth";
import {
  resolveSelectedProfileId,
  writeSelectedProfileId,
} from "../auth/selectedProfile";
import { historyLocation } from "../history/historyArchive";

export function MorePage() {
  const { user, logout } = useAuth();
  const profiles = user?.profiles || [];
  const [explicitProfileId, setExplicitProfileId] = useState<number | null>(
    null,
  );
  const selectedProfileId = resolveSelectedProfileId(
    profiles,
    explicitProfileId,
  );

  useEffect(() => {
    if (selectedProfileId != null) {
      writeSelectedProfileId(selectedProfileId);
    }
  }, [selectedProfileId]);

  const {
    data: totalCost,
    isLoading: costLoading,
    isError: costError,
  } = useQuery({
    queryKey: ["total-cost", selectedProfileId],
    queryFn: () => historyApi.getTotalCost(selectedProfileId ?? undefined),
    staleTime: 30000,
    enabled: profiles.length === 0 || selectedProfileId != null,
  });

  const hasCostUsage =
    totalCost != null &&
    (totalCost.total_tokens > 0 ||
      !!totalCost.unmeasured_calls ||
      !!totalCost.unpriced_calls);

  return (
    <div className="max-w-3xl mx-auto space-y-6">
      <header>
        <h1 className="text-2xl font-bold text-text-primary">더보기</h1>
        <p className="mt-1 text-sm text-text-secondary">
          보관함, AI 분석 비용, 스트레칭 관리 및 계정 설정
        </p>
      </header>

      {profiles.length > 1 && (
        <section className="rounded-xl border border-border bg-bg-elevated p-4">
          <label
            htmlFor="more-profile-select"
            className="block text-xs font-medium text-text-muted mb-2"
          >
            선택된 프로필
          </label>
          <select
            id="more-profile-select"
            value={selectedProfileId ?? ""}
            onChange={(event) => {
              const next = Number(event.target.value);
              setExplicitProfileId(next);
              writeSelectedProfileId(next);
            }}
            className="w-full sm:w-64 min-h-11 rounded-lg border border-border bg-bg-secondary px-3 py-2 text-base sm:text-sm text-text-primary focus:outline-none focus:ring-2 focus:ring-accent/50"
          >
            {profiles.map((profile) => (
              <option key={profile.id} value={profile.id}>
                {profile.name}
              </option>
            ))}
          </select>
        </section>
      )}

      <section aria-label="관리 메뉴" className="grid grid-cols-1 sm:grid-cols-2 gap-3">
        <Link
          to={historyLocation(selectedProfileId, true)}
          className="min-h-14 flex items-center justify-between gap-3 rounded-xl border border-border bg-bg-elevated p-4 hover:border-accent/40 hover:bg-bg-secondary/70 transition-colors"
        >
          <div className="min-w-0">
            <p className="text-sm font-semibold text-text-primary">보관함</p>
            <p className="mt-0.5 text-xs text-text-secondary">
              보관한 운동 기록 조회 및 복원
            </p>
          </div>
          <span aria-hidden="true" className="shrink-0 text-text-muted">
            →
          </span>
        </Link>

        <Link
          to="/stretches/manage"
          className="min-h-14 flex items-center justify-between gap-3 rounded-xl border border-border bg-bg-elevated p-4 hover:border-accent/40 hover:bg-bg-secondary/70 transition-colors"
        >
          <div className="min-w-0">
            <p className="text-sm font-semibold text-text-primary">
              스트레칭 카탈로그 관리
            </p>
            <p className="mt-0.5 text-xs text-text-secondary">
              기본 스트레칭 항목·영상·별칭 편집
            </p>
          </div>
          <span aria-hidden="true" className="shrink-0 text-text-muted">
            →
          </span>
        </Link>
      </section>

      <section
        aria-label="누적 AI 분석 비용 및 토큰 통계"
        className="rounded-xl border border-border bg-bg-elevated p-5 space-y-4"
      >
        <div className="flex items-center gap-3">
          <div className="w-10 h-10 rounded-lg bg-bg-secondary flex items-center justify-center text-lg shrink-0">
            🪙
          </div>
          <div>
            <h2 className="text-base font-semibold text-text-primary">
              누적 AI 분석 비용
            </h2>
            <p className="text-xs text-text-muted">
              선택한 프로필의 누적 모델 사용량 및 추정 비용
            </p>
          </div>
        </div>

        {costLoading ? (
          <div className="animate-pulse space-y-2">
            <div className="h-6 w-40 rounded bg-bg-tertiary" />
            <div className="h-4 w-56 rounded bg-bg-tertiary" />
          </div>
        ) : costError ? (
          <p role="alert" className="text-sm text-error">
            AI 분석 비용 정보를 불러오지 못했습니다.
          </p>
        ) : hasCostUsage && totalCost ? (
          <div className="space-y-4">
            <div className="flex flex-wrap items-baseline gap-2">
              <span className="text-2xl font-bold text-text-primary">
                ${totalCost.cost_usd.toFixed(3)}
              </span>
              <span className="text-sm font-medium text-text-muted">
                (₩{Math.round(totalCost.cost_krw).toLocaleString()})
              </span>
              {!!totalCost.unmeasured_calls && (
                <span className="text-xs text-warning">
                  사용량 미제공 {totalCost.unmeasured_calls}건
                </span>
              )}
              {!!totalCost.unpriced_calls && (
                <span className="text-xs text-warning">
                  금액 미산정 {totalCost.unpriced_calls}건
                </span>
              )}
            </div>

            <div className="grid grid-cols-3 gap-3 rounded-lg border border-border bg-bg-secondary/60 p-3 text-xs">
              <div>
                <span className="block text-text-muted">총 사용 토큰</span>
                <span className="mt-0.5 block font-mono font-semibold text-text-primary">
                  {totalCost.total_tokens.toLocaleString()}
                </span>
              </div>
              <div>
                <span className="block text-text-muted">입력 (Prompt)</span>
                <span className="mt-0.5 block font-mono font-semibold text-text-primary">
                  {totalCost.prompt_tokens.toLocaleString()}
                </span>
              </div>
              <div>
                <span className="block text-text-muted">출력 (Candidate)</span>
                <span className="mt-0.5 block font-mono font-semibold text-text-primary">
                  {totalCost.candidate_tokens.toLocaleString()}
                </span>
              </div>
            </div>
          </div>
        ) : (
          <p className="text-sm text-text-secondary">
            아직 기록된 AI 분석 사용량이 없습니다.
          </p>
        )}
      </section>

      <section
        aria-label="계정"
        className="rounded-xl border border-border bg-bg-elevated p-5 flex flex-wrap items-center justify-between gap-4"
      >
        <div>
          <h2 className="text-sm font-semibold text-text-primary">계정</h2>
          <p className="mt-0.5 text-sm text-text-secondary">
            {user?.username || "로그인됨"}
          </p>
        </div>
        <button
          type="button"
          onClick={() => void logout()}
          className="min-h-11 rounded-lg border border-border bg-bg-secondary px-4 py-2 text-sm font-medium text-text-primary hover:bg-bg-tertiary transition-colors cursor-pointer"
        >
          로그아웃
        </button>
      </section>
    </div>
  );
}
