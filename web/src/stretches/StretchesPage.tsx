import { useState, useMemo, useEffect, useRef } from 'react';
import { Link } from 'react-router-dom';
import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { historyApi, type AnalysisResult, type StretchRecommendation } from '../api/history';
import {
  stretchesApi,
  buildStretchLookup,
  normalizeStretchKey,
  type Stretch,
} from '../api/stretches';
import { useAuth } from '../auth/useAuth';
import {
  resolveSelectedProfileId,
  writeSelectedProfileId,
} from '../auth/selectedProfile';

interface EnrichedStretchRecommendation extends StretchRecommendation {
  session_id?: string;
  profile_id?: number;
  session_date?: string;
  workout_type?: string;
  resolvedCatalogEntry?: Stretch;
}

const TARGET_CATEGORIES = [
  { id: 'All', label: '전체' },
  { id: 'Hips & Glutes', label: '고관절·둔근' },
  { id: 'Legs & Ankles', label: '하체·발목' },
  { id: 'Chest & Shoulders', label: '가슴·어깨' },
  { id: 'Spine & Back', label: '척추·등' },
  { id: 'Arms & Neck', label: '팔·목' },
] as const;

type CategoryId = (typeof TARGET_CATEGORIES)[number]['id'];

function getCategoryColor(category: string): { bg: string; text: string; border: string } {
  const normalized = category.toLowerCase();
  if (normalized.includes('hip') || normalized.includes('glute')) {
    return { bg: 'bg-indigo-500/10', text: 'text-indigo-400', border: 'border-indigo-500/20' };
  }
  if (normalized.includes('leg') || normalized.includes('ankle') || normalized.includes('calf') || normalized.includes('hamstring')) {
    return { bg: 'bg-emerald-500/10', text: 'text-emerald-400', border: 'border-emerald-500/20' };
  }
  if (normalized.includes('chest') || normalized.includes('shoulder') || normalized.includes('pec')) {
    return { bg: 'bg-amber-500/10', text: 'text-amber-400', border: 'border-amber-500/20' };
  }
  if (normalized.includes('spine') || normalized.includes('back') || normalized.includes('thoracic')) {
    return { bg: 'bg-purple-500/10', text: 'text-purple-400', border: 'border-purple-500/20' };
  }
  if (normalized.includes('arm') || normalized.includes('neck') || normalized.includes('wrist')) {
    return { bg: 'bg-sky-500/10', text: 'text-sky-400', border: 'border-sky-500/20' };
  }
  return { bg: 'bg-accent/10', text: 'text-accent', border: 'border-accent/20' };
}

function parseWorkoutSummary(output?: string): string | undefined {
  if (!output) return undefined;
  try {
    const parsed = JSON.parse(output);
    return parsed.workout_type || parsed.overall_summary;
  } catch {
    return undefined;
  }
}

function formatDate(dateStr: string) {
  const d = new Date(dateStr);
  if (Number.isNaN(d.getTime())) return '';
  return `${d.getMonth() + 1}월 ${d.getDate()}일`;
}

function filterStretches(
  items: EnrichedStretchRecommendation[],
  activeCategory: CategoryId,
  searchQuery: string,
): EnrichedStretchRecommendation[] {
  let result = items;

  if (activeCategory !== 'All') {
    const catLower = activeCategory.toLowerCase();
    result = result.filter((item) => {
      const target = item.target_area.toLowerCase();
      if (catLower.includes('hip') || catLower.includes('glute')) {
        return target.includes('hip') || target.includes('glute') || target.includes('pelvis');
      }
      if (catLower.includes('leg') || catLower.includes('ankle')) {
        return target.includes('leg') || target.includes('ankle') || target.includes('calf') || target.includes('hamstring') || target.includes('knee');
      }
      if (catLower.includes('chest') || catLower.includes('shoulder')) {
        return target.includes('chest') || target.includes('shoulder') || target.includes('pec') || target.includes('deltoid');
      }
      if (catLower.includes('spine') || catLower.includes('back')) {
        return target.includes('spine') || target.includes('back') || target.includes('thoracic') || target.includes('lumbar');
      }
      if (catLower.includes('arm') || catLower.includes('neck')) {
        return target.includes('arm') || target.includes('neck') || target.includes('wrist') || target.includes('forearm');
      }
      return target.includes(catLower);
    });
  }

  if (searchQuery.trim()) {
    const q = searchQuery.toLowerCase();
    result = result.filter(
      (item) =>
        item.stretch.toLowerCase().includes(q) ||
        item.target_area.toLowerCase().includes(q) ||
        item.reason.toLowerCase().includes(q) ||
        (item.caution && item.caution.toLowerCase().includes(q)) ||
        (item.resolvedCatalogEntry?.description &&
          item.resolvedCatalogEntry.description.toLowerCase().includes(q)),
    );
  }

  return result;
}

function StretchTimerModal({
  stretch,
  resolvedInstruction,
  onClose,
}: {
  stretch: StretchRecommendation;
  resolvedInstruction?: Stretch;
  onClose: () => void;
}) {
  const [secondsLeft, setSecondsLeft] = useState(60);
  const [isRunning, setIsRunning] = useState(false);
  const timerRef = useRef<ReturnType<typeof setInterval> | null>(null);

  useEffect(() => {
    if (isRunning && secondsLeft > 0) {
      timerRef.current = setInterval(() => {
        setSecondsLeft((prev) => prev - 1);
      }, 1000);
    } else if (secondsLeft === 0) {
      setIsRunning(false);
    }
    return () => {
      if (timerRef.current) clearInterval(timerRef.current);
    };
  }, [isRunning, secondsLeft]);

  const toggleTimer = () => setIsRunning((prev) => !prev);
  const resetTimer = (secs: number) => {
    setIsRunning(false);
    setSecondsLeft(secs);
  };

  const progressPercent = Math.max(0, Math.min(100, ((60 - secondsLeft) / 60) * 100));

  const descriptionText = resolvedInstruction?.description || stretch.reason;

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 backdrop-blur-sm p-4 overflow-y-auto">
      <div className="bg-bg-elevated border border-border rounded-2xl p-6 max-w-md w-full shadow-2xl relative animate-in fade-in zoom-in-95 duration-200 my-8">
        <button
          type="button"
          onClick={onClose}
          className="absolute top-3 right-3 min-h-11 min-w-11 inline-flex items-center justify-center text-text-muted hover:text-text-primary rounded-lg hover:bg-bg-tertiary transition-colors z-10"
          aria-label="타이머 닫기"
        >
          <svg className="w-5 h-5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
            <path strokeLinecap="round" strokeLinejoin="round" strokeWidth={2} d="M6 18L18 6M6 6l12 12" />
          </svg>
        </button>

        {/* Media Preview inside timer modal */}
        {resolvedInstruction && (resolvedInstruction.image_url || resolvedInstruction.video_url) ? (
          <div className="mb-4 grid gap-2">
            {resolvedInstruction.image_url && (
              <div className="overflow-hidden rounded-xl border border-border bg-black max-h-48 flex items-center justify-center">
                <img
                  src={resolvedInstruction.image_url}
                  alt={stretch.stretch}
                  className="w-full h-48 object-cover rounded-xl"
                />
              </div>
            )}
            {resolvedInstruction.video_url && (
              <div className="overflow-hidden rounded-xl border border-border bg-black max-h-48 flex items-center justify-center">
                <video
                  src={resolvedInstruction.video_url}
                  controls
                  muted
                  playsInline
                  preload="metadata"
                  className="w-full h-48 object-contain rounded-xl"
                />
              </div>
            )}
          </div>
        ) : null}

        <div className="flex items-center gap-2 mb-2 pr-10">
          <span className="text-xs font-semibold px-2.5 py-0.5 rounded-md bg-accent/10 text-accent border border-accent/20">
            {stretch.target_area}
          </span>
          {stretch.provisional && (
            <span className="text-xs font-semibold px-2 py-0.5 rounded bg-amber-500/20 text-amber-300">
              임시 추천
            </span>
          )}
        </div>

        <h3 className="text-xl font-bold text-text-primary mb-1">{stretch.stretch}</h3>
        <p className="text-xs text-text-secondary mb-6 leading-relaxed">{descriptionText}</p>

        {/* Timer display */}
        <div className="bg-bg-secondary border border-border rounded-xl p-6 flex flex-col items-center justify-center mb-5 relative overflow-hidden">
          <div
            className="absolute bottom-0 left-0 top-0 bg-accent/10 transition-all duration-1000 ease-linear"
            style={{ width: `${progressPercent}%` }}
          />
          <div className="relative z-10 text-center">
            <div className="text-4xl font-mono font-bold text-accent mb-1">
              {Math.floor(secondsLeft / 60)}:{String(secondsLeft % 60).padStart(2, '0')}
            </div>
            <div className="text-xs text-text-muted">
              {stretch.duration_hint || '권장 60초 유지'}
            </div>
          </div>
        </div>

        {/* Preset time buttons */}
        <div className="flex flex-wrap justify-center gap-2 mb-5">
          {[30, 45, 60, 90, 120].map((secs) => (
            <button
              key={secs}
              type="button"
              onClick={() => resetTimer(secs)}
              className={`min-h-10 px-3 py-1.5 rounded-lg text-xs font-medium border transition-colors ${
                secondsLeft === secs && !isRunning
                  ? 'bg-accent text-white border-accent'
                  : 'bg-bg-secondary text-text-secondary border-border hover:bg-bg-tertiary'
              }`}
            >
              {secs}초
            </button>
          ))}
        </div>

        {/* Timer controls */}
        <div className="flex gap-3">
          <button
            type="button"
            onClick={toggleTimer}
            className={`min-h-11 flex-1 py-3 rounded-xl text-sm font-semibold text-white transition-all shadow-md ${
              isRunning
                ? 'bg-amber-600 hover:bg-amber-500'
                : 'bg-accent hover:bg-accent-hover'
            }`}
          >
            {isRunning ? '타이머 일시정지' : secondsLeft === 0 ? '타이머 다시 시작' : '타이머 시작'}
          </button>
          <button
            type="button"
            onClick={() => resetTimer(60)}
            className="min-h-11 px-4 py-3 rounded-xl text-sm font-medium bg-bg-secondary border border-border text-text-secondary hover:text-text-primary hover:bg-bg-tertiary transition-colors"
          >
            초기화
          </button>
        </div>

        {stretch.caution && (
          <div className="mt-4 p-3 rounded-lg bg-amber-500/10 border border-amber-500/20 text-amber-300 text-xs flex items-start gap-2">
            <span>⚠️</span>
            <span>{stretch.caution}</span>
          </div>
        )}
      </div>
    </div>
  );
}

function StretchRecommendationCard({
  rec,
  cardKey,
  effectiveProfileId,
  isExpanded,
  onToggleExpand,
  onStartTimer,
}: {
  rec: EnrichedStretchRecommendation;
  cardKey: string;
  effectiveProfileId: number | null;
  isExpanded: boolean;
  onToggleExpand: (key: string) => void;
  onStartTimer: (rec: EnrichedStretchRecommendation) => void;
}) {
  const colors = getCategoryColor(rec.target_area);
  const resolved = rec.resolvedCatalogEntry;
  const isLongReason = rec.reason.length > 120;

  return (
    <div className="bg-bg-elevated border border-border rounded-2xl p-5 flex flex-col justify-between hover:border-accent/40 transition-all duration-200 group shadow-sm hover:shadow-md">
      <div>
        {/* Media Thumbnail & Video */}
        {resolved && (resolved.image_url || resolved.video_url) ? (
          <div className="mb-4 grid gap-2">
            {resolved.image_url && (
              <div className="overflow-hidden rounded-xl border border-border bg-black max-h-48 flex items-center justify-center">
                <img
                  src={resolved.image_url}
                  alt={rec.stretch}
                  className="w-full h-48 object-cover rounded-xl"
                />
              </div>
            )}
            {resolved.video_url && (
              <div className="overflow-hidden rounded-xl border border-border bg-black max-h-48 flex items-center justify-center">
                <video
                  src={resolved.video_url}
                  controls
                  muted
                  playsInline
                  preload="metadata"
                  className="w-full h-48 object-contain rounded-xl"
                />
              </div>
            )}
          </div>
        ) : null}

        {/* Card Header */}
        <div className="flex flex-wrap items-center justify-between gap-2 mb-2.5">
          <span className={`text-xs font-semibold px-2.5 py-1 rounded-lg border ${colors.bg} ${colors.text} ${colors.border}`}>
            {rec.target_area}
          </span>
          <div className="flex items-center gap-1.5">
            {rec.session_id && (
              <span className="text-xs font-medium px-2 py-0.5 rounded bg-accent/10 text-accent border border-accent/20">
                AI 추천
              </span>
            )}
            {rec.provisional && (
              <span className="text-xs font-semibold px-2 py-0.5 rounded bg-amber-500/20 text-amber-300">
                임시 추천
              </span>
            )}
          </div>
        </div>

        {/* Title & Duration */}
        <h3 className="text-lg font-bold text-text-primary group-hover:text-accent transition-colors leading-snug">
          {rec.stretch}
        </h3>

        {(rec.duration_hint || resolved?.duration_hint) && (
          <div className="mt-1.5 inline-flex items-center gap-1.5 text-xs text-text-secondary font-medium">
            <span>⏱️</span>
            <span>{rec.duration_hint || resolved?.duration_hint}</span>
          </div>
        )}

        {/* Rationale / Description */}
        <div className="mt-3 p-3 rounded-xl bg-bg-secondary border border-border-subtle space-y-1">
          <p
            className={`text-xs text-text-secondary leading-relaxed ${
              isLongReason && !isExpanded ? 'line-clamp-3' : ''
            }`}
          >
            {rec.reason}
          </p>
          {isLongReason && (
            <button
              type="button"
              onClick={() => onToggleExpand(cardKey)}
              aria-expanded={isExpanded}
              className="mt-1 inline-flex min-h-9 items-center text-xs font-semibold text-accent hover:underline"
            >
              {isExpanded ? '접기' : '더보기'}
            </button>
          )}
          {resolved?.description && resolved.description !== rec.reason && (
            <details className="mt-2 border-t border-border-subtle pt-2">
              <summary className="min-h-9 flex items-center cursor-pointer text-xs font-medium text-text-muted hover:text-text-primary">
                동작 설명 보기
              </summary>
              <p className="mt-1 text-xs text-text-muted leading-relaxed">
                {resolved.description}
              </p>
            </details>
          )}
        </div>

        {/* Caution Warning */}
        {(rec.caution || resolved?.caution) && (
          <div className="mt-2.5 p-2.5 rounded-lg bg-amber-500/10 border border-amber-500/20 text-amber-300 text-xs leading-snug flex items-start gap-1.5">
            <span className="shrink-0">⚠️</span>
            <span>{rec.caution || resolved?.caution}</span>
          </div>
        )}
      </div>

      {/* Footer Actions */}
      <div className="mt-4 pt-3 border-t border-border-subtle flex flex-wrap items-center justify-between gap-2 text-xs">
        {rec.session_id ? (
          <Link
            to={`/sessions/${rec.session_id}?profile_id=${rec.profile_id ?? effectiveProfileId}`}
            className="min-h-10 inline-flex items-center gap-1 text-text-muted hover:text-accent transition-colors font-medium text-xs"
          >
            <span>🔗</span>
            <span>{rec.session_date ? `${rec.session_date} 운동 분석 기반` : '추천 출처 운동 보기'}</span>
          </Link>
        ) : (
          <span className="text-xs text-text-muted">기본 카탈로그</span>
        )}

        <button
          type="button"
          onClick={() => onStartTimer(rec)}
          className="min-h-11 sm:min-h-9 px-3.5 py-2 rounded-lg bg-accent/10 hover:bg-accent/20 text-accent font-semibold border border-accent/20 transition-all inline-flex items-center gap-1.5"
        >
          <span>⏱️</span>
          <span>타이머 시작</span>
        </button>
      </div>
    </div>
  );
}

export function StretchesPage() {
  const { user } = useAuth();
  const profiles = user?.profiles || [];
  const [selectedProfileId, setSelectedProfileId] = useState<number | null>(
    () => resolveSelectedProfileId(profiles),
  );
  const effectiveProfileId = resolveSelectedProfileId(profiles, selectedProfileId);
  const [activeCategory, setActiveCategory] = useState<CategoryId>('All');
  const [searchQuery, setSearchQuery] = useState<string>('');
  const [activeTimerStretch, setActiveTimerStretch] = useState<EnrichedStretchRecommendation | null>(null);
  const [expandedReasons, setExpandedReasons] = useState<Set<string>>(() => new Set<string>());

  const toggleExpandedReason = (key: string) => {
    setExpandedReasons((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  // Fetch DB Catalog
  const { data: dbCatalog = [] } = useQuery({
    queryKey: ['stretches'],
    queryFn: stretchesApi.list,
    staleTime: 10 * 60 * 1000,
  });

  const stretchLookup = useMemo(() => buildStretchLookup(dbCatalog), [dbCatalog]);

  const { data, isLoading, error } = useInfiniteQuery({
    queryKey: ['history-stretches', effectiveProfileId],
    queryFn: ({ pageParam }) => historyApi.list(effectiveProfileId!, pageParam, 50),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (lastPage) => {
      if (!lastPage || lastPage.length < 50) return undefined;
      return lastPage[lastPage.length - 1].id;
    },
    enabled: !!effectiveProfileId,
  });

  const allSessions: AnalysisResult[] = useMemo(() => {
    if (!data) return [];
    return data.pages.flatMap((page) => page);
  }, [data]);

  // Extract and de-duplicate stretch recommendations across all sessions, resolving against catalog
  const enrichedStretches = useMemo<EnrichedStretchRecommendation[]>(() => {
    const list: EnrichedStretchRecommendation[] = [];
    const seen = new Set<string>();

    for (const session of allSessions) {
      if (!session.stretch_recommendations) continue;
      try {
        const parsed = typeof session.stretch_recommendations === 'string'
          ? JSON.parse(session.stretch_recommendations)
          : session.stretch_recommendations;

        if (Array.isArray(parsed)) {
          for (const item of parsed as StretchRecommendation[]) {
            const key = `${item.stretch.toLowerCase()}-${session.session_id}`;
            if (!seen.has(key)) {
              seen.add(key);
              const resolved = stretchLookup.get(normalizeStretchKey(item.stretch));
              list.push({
                ...item,
                session_id: session.session_id,
                profile_id: session.profile_id,
                session_date: formatDate(session.workout_at || session.created_at),
                workout_type: parseWorkoutSummary(session.output),
                resolvedCatalogEntry: resolved,
              });
            }
          }
        }
      } catch {
        // Skip invalid JSON
      }
    }

    return list;
  }, [allSessions, stretchLookup]);

  // Map DB Catalog as standard items
  const catalogAsFallbackStretches = useMemo<EnrichedStretchRecommendation[]>(() => {
    return dbCatalog.map((s) => ({
      stretch: s.name,
      target_area: s.target_area || 'General',
      reason: s.description || '기본 회복 모빌리티 스트레칭입니다.',
      duration_hint: s.duration_hint,
      caution: s.caution,
      resolvedCatalogEntry: s,
    }));
  }, [dbCatalog]);

  const hasAIStretches = enrichedStretches.length > 0;

  const filteredAiStretches = useMemo(
    () => filterStretches(enrichedStretches, activeCategory, searchQuery),
    [enrichedStretches, activeCategory, searchQuery],
  );

  const filteredCatalogStretches = useMemo(
    () => filterStretches(catalogAsFallbackStretches, activeCategory, searchQuery),
    [catalogAsFallbackStretches, activeCategory, searchQuery],
  );

  const visiblePrimaryStretches = hasAIStretches ? filteredAiStretches : filteredCatalogStretches;
  const resetFilters = () => {
    setActiveCategory('All');
    setSearchQuery('');
  };

  return (
    <div className="max-w-6xl mx-auto space-y-6">
      {/* Compact Header */}
      <div className="flex flex-col md:flex-row md:items-center justify-between gap-4 border-b border-border/70 pb-4">
        <div className="min-w-0">
          <h1 className="text-2xl font-bold text-text-primary">맞춤 스트레칭</h1>
          <p className="text-sm text-text-secondary mt-1">
            운동 분석으로 추천된 루틴과 기본 모빌리티 카탈로그를 확인하세요.
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-3">
          <Link
            to="/stretches/manage"
            className="hidden md:inline-flex min-h-10 px-3.5 py-2 bg-bg-elevated hover:bg-bg-tertiary border border-border text-text-primary text-xs font-semibold rounded-xl transition-all items-center gap-1.5"
          >
            <span>⚙️</span>
            <span>카탈로그 관리</span>
          </Link>

          {profiles.length > 1 && (
            <div className="flex items-center gap-2">
              <label htmlFor="profile-select" className="text-xs text-text-muted">프로필:</label>
              <select
                id="profile-select"
                value={effectiveProfileId ?? ''}
                onChange={(e) => {
                  const next = Number(e.target.value);
                  setSelectedProfileId(next);
                  writeSelectedProfileId(next);
                }}
                className="min-h-11 sm:min-h-10 bg-bg-secondary border border-border rounded-lg px-3 py-2 text-base sm:text-sm text-text-primary focus:outline-none focus:ring-2 focus:ring-accent/50"
              >
                {profiles.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </select>
            </div>
          )}
        </div>
      </div>

      {/* Filter Bar & Search */}
      <div className="flex flex-col md:flex-row items-stretch md:items-center justify-between gap-3">
        {/* Category Pills */}
        <div className="flex items-center gap-1.5 overflow-x-auto pb-1 md:pb-0">
          {TARGET_CATEGORIES.map((cat) => {
            const isActive = activeCategory === cat.id;
            return (
              <button
                key={cat.id}
                type="button"
                aria-pressed={isActive}
                onClick={() => setActiveCategory(cat.id)}
                className={`min-h-11 sm:min-h-9 shrink-0 px-3.5 py-2 rounded-xl text-xs font-semibold whitespace-nowrap transition-all duration-200 ${
                  isActive
                    ? 'bg-accent text-white shadow-sm'
                    : 'bg-bg-elevated text-text-secondary hover:text-text-primary hover:bg-bg-tertiary border border-border'
                }`}
              >
                {cat.label}
              </button>
            );
          })}
        </div>

        {/* Search Input (16px on mobile prevents iOS Safari auto-zoom) */}
        <div className="relative min-w-[240px]">
          <input
            type="text"
            placeholder="스트레칭 이름 또는 부위 검색..."
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            className="w-full min-h-11 bg-bg-elevated border border-border rounded-xl px-4 pr-11 py-2.5 text-base sm:text-sm text-text-primary placeholder:text-text-muted focus:outline-none focus:ring-2 focus:ring-accent/50 transition-all"
          />
          {searchQuery && (
            <button
              type="button"
              onClick={() => setSearchQuery('')}
              aria-label="검색어 지우기"
              className="absolute right-1 top-1/2 -translate-y-1/2 min-h-10 min-w-10 inline-flex items-center justify-center text-text-muted hover:text-text-primary text-xs"
            >
              ✕
            </button>
          )}
        </div>
      </div>

      {/* Notice Banner for Catalog Fallback */}
      {!hasAIStretches && !isLoading && (
        <div className="rounded-xl border border-indigo-500/20 bg-indigo-500/10 p-4 flex items-start gap-3">
          <span className="text-lg">💡</span>
          <div>
            <h4 className="text-sm font-semibold text-indigo-300">기본 모빌리티 카탈로그</h4>
            <p className="text-xs text-indigo-200/80 mt-0.5 leading-relaxed">
              운동 영상을 업로드하고 분석을 완료하면 내 동작에 맞춘 추천 스트레칭이 상단에 표시됩니다.
            </p>
          </div>
        </div>
      )}

      {/* Loading Skeleton */}
      {isLoading && (
        <div className="grid gap-4 md:grid-cols-2 lg:grid-cols-3">
          {[1, 2, 3, 4, 5, 6].map((i) => (
            <div key={i} className="bg-bg-elevated border border-border rounded-xl p-5 animate-pulse space-y-3">
              <div className="h-4 bg-bg-tertiary rounded w-1/3" />
              <div className="h-5 bg-bg-tertiary rounded w-2/3" />
              <div className="h-12 bg-bg-tertiary rounded w-full" />
              <div className="h-4 bg-bg-tertiary rounded w-1/2" />
            </div>
          ))}
        </div>
      )}

      {/* Error state */}
      {error && !isLoading && (
        <div className="bg-error/10 border border-error/30 text-error rounded-xl p-4 text-sm">
          운동 기록에서 맞춤 스트레칭 추천을 불러오지 못했습니다.
        </div>
      )}

      {/* Empty Results State */}
      {!isLoading && visiblePrimaryStretches.length === 0 && (!hasAIStretches || filteredCatalogStretches.length === 0) && (
        <div className="text-center py-14 bg-bg-elevated border border-border rounded-2xl p-6">
          <div className="w-12 h-12 rounded-full bg-bg-tertiary flex items-center justify-center mx-auto mb-3 text-2xl">
            🔍
          </div>
          <h3 className="text-base font-semibold text-text-primary">조건에 맞는 스트레칭이 없습니다</h3>
          <p className="text-xs text-text-secondary mt-1">
            검색어를 바꾸거나 다른 부위 카테고리를 선택해보세요.
          </p>
          <button
            type="button"
            onClick={resetFilters}
            className="mt-4 min-h-11 sm:min-h-9 px-4 py-2 bg-accent/10 text-accent border border-accent/20 rounded-xl text-xs font-semibold hover:bg-accent/20 transition-colors"
          >
            필터 초기화
          </button>
        </div>
      )}

      {/* Primary Section: Personalized AI Recommendations OR Fallback Catalog */}
      {!isLoading && hasAIStretches && (
        <section aria-label="내 운동 분석 기반 추천" className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h2 className="text-base font-semibold text-text-primary">
                내 운동 분석 기반 추천 ({filteredAiStretches.length})
              </h2>
              <p className="text-xs text-text-muted mt-0.5">
                완료된 운동에서 관찰된 자세와 피로 부위를 기준으로 추천되었습니다.
              </p>
            </div>
          </div>

          {filteredAiStretches.length > 0 ? (
            <div className="grid gap-5 md:grid-cols-2 lg:grid-cols-3">
              {filteredAiStretches.map((rec, idx) => {
                const cardKey = `ai-${rec.stretch}-${rec.session_id ?? idx}`;
                return (
                  <StretchRecommendationCard
                    key={cardKey}
                    cardKey={cardKey}
                    rec={rec}
                    effectiveProfileId={effectiveProfileId}
                    isExpanded={expandedReasons.has(cardKey)}
                    onToggleExpand={toggleExpandedReason}
                    onStartTimer={setActiveTimerStretch}
                  />
                );
              })}
            </div>
          ) : filteredCatalogStretches.length > 0 ? (
            <div className="rounded-xl border border-border bg-bg-elevated/60 p-4 flex flex-wrap items-center justify-between gap-3">
              <p className="text-xs text-text-secondary">
                선택한 조건에 맞는 개인화 추천이 없습니다. 아래 기본 카탈로그를 확인하거나 필터를 초기화해보세요.
              </p>
              <button
                type="button"
                onClick={resetFilters}
                className="min-h-10 sm:min-h-8 px-3 py-1.5 rounded-lg bg-accent/10 text-accent border border-accent/20 text-xs font-semibold hover:bg-accent/20 transition-colors"
              >
                필터 초기화
              </button>
            </div>
          ) : null}
        </section>
      )}

      {!isLoading && !hasAIStretches && filteredCatalogStretches.length > 0 && (
        <section aria-label="기본 모빌리티 카탈로그" className="grid gap-5 md:grid-cols-2 lg:grid-cols-3">
          {filteredCatalogStretches.map((rec, idx) => {
            const cardKey = `fallback-${rec.resolvedCatalogEntry?.id ?? rec.stretch}-${idx}`;
            return (
              <StretchRecommendationCard
                key={cardKey}
                cardKey={cardKey}
                rec={rec}
                effectiveProfileId={effectiveProfileId}
                isExpanded={expandedReasons.has(cardKey)}
                onToggleExpand={toggleExpandedReason}
                onStartTimer={setActiveTimerStretch}
              />
            );
          })}
        </section>
      )}

      {/* Separated Catalog Section when Personalized AI Stretches exist */}
      {!isLoading && hasAIStretches && catalogAsFallbackStretches.length > 0 && (
        <details className="rounded-2xl border border-border bg-bg-elevated/40 p-4 sm:p-5">
          <summary className="min-h-11 flex items-center justify-between gap-2 cursor-pointer text-sm font-semibold text-text-primary hover:text-accent transition-colors">
            <span>기본 모빌리티 카탈로그 전체 보기 ({filteredCatalogStretches.length})</span>
            <span className="text-xs font-normal text-text-muted">펼쳐서 보기</span>
          </summary>
          {filteredCatalogStretches.length > 0 ? (
            <div className="mt-4 grid gap-5 md:grid-cols-2 lg:grid-cols-3">
              {filteredCatalogStretches.map((rec, idx) => {
                const cardKey = `catalog-${rec.resolvedCatalogEntry?.id ?? rec.stretch}-${idx}`;
                return (
                  <StretchRecommendationCard
                    key={cardKey}
                    cardKey={cardKey}
                    rec={rec}
                    effectiveProfileId={effectiveProfileId}
                    isExpanded={expandedReasons.has(cardKey)}
                    onToggleExpand={toggleExpandedReason}
                    onStartTimer={setActiveTimerStretch}
                  />
                );
              })}
            </div>
          ) : (
            <p className="mt-4 text-xs text-text-secondary">
              검색 조건에 맞는 카탈로그 항목이 없습니다.
            </p>
          )}
        </details>
      )}

      {/* Timer Modal */}
      {activeTimerStretch && (
        <StretchTimerModal
          stretch={activeTimerStretch}
          resolvedInstruction={activeTimerStretch.resolvedCatalogEntry}
          onClose={() => setActiveTimerStretch(null)}
        />
      )}
    </div>
  );
}
