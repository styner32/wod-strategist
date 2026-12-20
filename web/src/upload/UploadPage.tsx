import { useState, useRef, type FormEvent, type ChangeEvent } from 'react';
import { useNavigate } from 'react-router-dom';
import { useAuth } from '../auth/useAuth';
import {
  resolveSelectedProfileId,
  writeSelectedProfileId,
} from '../auth/selectedProfile';
import { uploadApi, uploadToGCS, validateFileSize } from '../api/upload';

export function UploadPage() {
  const { user } = useAuth();
  const profiles = user?.profiles || [];
  const navigate = useNavigate();

  const [selectedProfileId, setSelectedProfileId] = useState<number>(
    () => resolveSelectedProfileId(profiles) ?? 0,
  );
  const effectiveProfileId = resolveSelectedProfileId(
    profiles,
    selectedProfileId || null,
  ) ?? 0;
  const [file, setFile] = useState<File | null>(null);
  const [workoutType, setWorkoutType] = useState('wod');
  const [wodDescription, setWodDescription] = useState('');
  const [targetAppearance, setTargetAppearance] = useState('');
  const [optionalOpen, setOptionalOpen] = useState<boolean>(() => {
    if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
      return window.matchMedia('(min-width: 768px)').matches;
    }
    return false;
  });
  const [uploading, setUploading] = useState(false);
  const [progress, setProgress] = useState(0);
  const [error, setError] = useState('');
  const [phase, setPhase] = useState<'idle' | 'uploading' | 'completing'>('idle');
  const fileInputRef = useRef<HTMLInputElement>(null);
  const uploadIdempotencyKeyRef = useRef<string | null>(null);

  const handleFileChange = (e: ChangeEvent<HTMLInputElement>) => {
    const f = e.target.files?.[0];
    if (!f) return;

    uploadIdempotencyKeyRef.current = null;
    const validationError = validateFileSize(f);
    if (validationError) {
      setError(validationError);
      setFile(null);
      return;
    }

    setError('');
    setFile(f);
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!file || !effectiveProfileId) return;

    setError('');
    setUploading(true);
    setPhase('uploading');
    setProgress(0);

    try {
      const idempotencyKey =
        uploadIdempotencyKeyRef.current ?? (uploadIdempotencyKeyRef.current = crypto.randomUUID());

      // 0. Register session on the backend
      const { session_id: sessionId } = await uploadApi.createSession({
        profile_id: effectiveProfileId,
        idempotency_key: idempotencyKey,
        workout_type: workoutType,
        wod_description: wodDescription.trim() || undefined,
        movements: [],
      });
      if (!sessionId) {
        throw new Error('운동 세션을 생성하지 못했습니다.');
      }

      // 1. Get signed upload URL
      const { upload_url, gcs_uri } = await uploadApi.getUploadUrl(
        sessionId,
        file.name,
        effectiveProfileId,
      );

      // 2. Upload file to GCS
      await uploadToGCS(upload_url, file, setProgress);

      // 3. Complete upload and enqueue analysis
      setPhase('completing');
      await uploadApi.completeUpload({
        session_id: sessionId,
        gcs_uri,
        profile_id: effectiveProfileId,
        workout_type: workoutType,
        movements: [],
        injuries: [],
        wod_description: wodDescription || undefined,
        ...(targetAppearance.trim() ? { appearance_hints: targetAppearance.trim() } : {}),
      });

      uploadIdempotencyKeyRef.current = null;

      // 4. Navigate to session detail
      navigate(`/sessions/${sessionId}?profile_id=${effectiveProfileId}`);
    } catch (err) {
      setError(err instanceof Error ? err.message : '업로드에 실패했습니다.');
      setPhase('idle');
    } finally {
      setUploading(false);
    }
  };

  const formatFileSize = (bytes: number) => {
    if (bytes >= 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} GB`;
    if (bytes >= 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(0)} MB`;
    return `${(bytes / 1024).toFixed(0)} KB`;
  };

  return (
    <div className="max-w-2xl mx-auto pb-8 md:pb-0">
      <div className="mb-5">
        <h1 className="text-2xl font-bold text-text-primary">운동 영상 업로드</h1>
        <p className="text-sm text-text-secondary mt-1">
          촬영한 운동 영상을 올리면 AI가 동작·구간·피드백을 분석합니다 (최대 2 GB).
        </p>
        <p className="mt-2 rounded-lg border border-border/70 bg-bg-secondary/60 px-3 py-2 text-xs text-text-muted leading-relaxed">
          전신이 잘 보이게 고정 촬영 · 업로드 후 보통 수 분 내 분석 완료 · 완료 후 수행 구간을 확정하세요
        </p>
      </div>

      <form
        onSubmit={handleSubmit}
        className="bg-bg-elevated border border-border rounded-xl p-5 sm:p-6 space-y-5"
      >
        {error && (
          <div role="alert" className="bg-error/10 border border-error/30 text-error text-sm rounded-lg px-4 py-3">
            {error}
          </div>
        )}

        {/* File picker */}
        <div>
          <label className="block text-sm font-medium text-text-secondary mb-2">
            영상 파일
          </label>
          <input
            ref={fileInputRef}
            type="file"
            accept="video/*"
            onChange={handleFileChange}
            className="hidden"
          />
          <button
            type="button"
            onClick={() => fileInputRef.current?.click()}
            className="w-full min-h-32 border-2 border-dashed border-border hover:border-accent/50 rounded-xl p-6 text-center cursor-pointer transition-colors group"
          >
            {file ? (
              <div className="flex items-center justify-center gap-3 min-w-0">
                <div className="w-10 h-10 rounded-lg bg-accent/10 flex items-center justify-center shrink-0">
                  <svg className="w-5 h-5 text-accent" fill="none" viewBox="0 0 24 24" stroke="currentColor" strokeWidth={1.5}>
                    <path strokeLinecap="round" strokeLinejoin="round" d="m15.75 10.5 4.72-4.72a.75.75 0 0 1 1.28.53v11.38a.75.75 0 0 1-1.28.53l-4.72-4.72M4.5 18.75h9a2.25 2.25 0 0 0 2.25-2.25v-9a2.25 2.25 0 0 0-2.25-2.25h-9A2.25 2.25 0 0 0 2.25 7.5v9a2.25 2.25 0 0 0 2.25 2.25Z" />
                  </svg>
                </div>
                <div className="text-left min-w-0">
                  <p className="text-sm font-medium text-text-primary truncate">{file.name}</p>
                  <p className="text-xs text-text-muted">{formatFileSize(file.size)}</p>
                </div>
              </div>
            ) : (
              <>
                <svg className="w-9 h-9 text-text-muted mx-auto mb-2.5 group-hover:text-accent transition-colors" fill="none" viewBox="0 0 24 24" stroke="currentColor" strokeWidth={1.5}>
                  <path strokeLinecap="round" strokeLinejoin="round" d="M3 16.5v2.25A2.25 2.25 0 0 0 5.25 21h13.5A2.25 2.25 0 0 0 21 18.75V16.5m-13.5-9L12 3m0 0 4.5 4.5M12 3v13.5" />
                </svg>
                <p className="text-sm font-medium text-text-secondary">
                  탭해서 운동 영상 선택
                </p>
                <p className="text-xs text-text-muted mt-1">
                  MP4, MOV, WebM · 최대 2 GB
                </p>
              </>
            )}
          </button>
        </div>

        {/* Profile */}
        {profiles.length > 1 && (
          <div>
            <label htmlFor="upload-profile" className="block text-sm font-medium text-text-secondary mb-1.5">
              프로필
            </label>
            <select
              id="upload-profile"
              value={effectiveProfileId}
              onChange={(e) => {
                const next = Number(e.target.value);
                setSelectedProfileId(next);
                writeSelectedProfileId(next);
              }}
              className="w-full min-h-11 bg-bg-secondary border border-border rounded-lg px-3 py-2.5 text-base sm:text-sm text-text-primary focus:outline-none focus:ring-2 focus:ring-accent/50"
            >
              {profiles.map((p) => (
                <option key={p.id} value={p.id}>{p.name}</option>
              ))}
            </select>
          </div>
        )}

        {/* Workout Type */}
        <div>
          <label htmlFor="upload-workout-type" className="block text-sm font-medium text-text-secondary mb-1.5">
            운동 종류
          </label>
          <select
            id="upload-workout-type"
            value={workoutType}
            onChange={(e) => setWorkoutType(e.target.value)}
            className="w-full min-h-11 bg-bg-secondary border border-border rounded-lg px-3 py-2.5 text-base sm:text-sm text-text-primary focus:outline-none focus:ring-2 focus:ring-accent/50"
          >
            <option value="wod">WOD (오늘의 본운동)</option>
            <option value="crossfit">크로스핏 (CrossFit)</option>
            <option value="weight_training">웨이트 트레이닝</option>
            <option value="surfing">서핑</option>
            <option value="yoga">요가</option>
          </select>
        </div>

        {/* Optional Metadata Collapsible (kept mounted in DOM for submission) */}
        <details
          open={optionalOpen}
          onToggle={(e) => setOptionalOpen(e.currentTarget.open)}
          className="rounded-xl border border-border/80 bg-bg-secondary/40 px-4 py-3"
        >
          <summary className="min-h-10 flex items-center justify-between gap-2 cursor-pointer text-xs font-semibold text-text-primary hover:text-accent transition-colors">
            <span>선택 입력 · WOD 설명 및 복장 힌트 (정확도 향상)</span>
            <span className="text-xs font-normal text-text-muted shrink-0">
              {optionalOpen ? '접기' : '입력'}
            </span>
          </summary>
          <div className="mt-4 space-y-4">
            {/* WOD / Workout Description */}
            <div>
              <label htmlFor="upload-wod-description" className="block text-sm font-medium text-text-secondary mb-1.5">
                WOD / 운동 설명 (선택)
              </label>
              <textarea
                id="upload-wod-description"
                value={wodDescription}
                onChange={(e) => setWodDescription(e.target.value)}
                placeholder="예: AMRAP 15 · 월볼 15, 로잉 15칼로리"
                rows={3}
                className="w-full min-h-11 bg-bg-secondary border border-border rounded-lg px-3 py-2.5 text-base sm:text-sm text-text-primary placeholder-text-muted focus:outline-none focus:ring-2 focus:ring-accent/50 resize-y"
              />
            </div>

            {/* Target Person Outfit / Appearance (Optional) */}
            <div>
              <label htmlFor="upload-target-appearance" className="block text-sm font-medium text-text-secondary mb-1.5">
                대상 인물 복장·인상착의 (선택)
              </label>
              <input
                type="text"
                id="upload-target-appearance"
                value={targetAppearance}
                onChange={(e) => setTargetAppearance(e.target.value)}
                placeholder="예: 검은 상의, 회색 반바지, 빨간 신발"
                className="w-full min-h-11 bg-bg-secondary border border-border rounded-lg px-3 py-2.5 text-base sm:text-sm text-text-primary placeholder-text-muted focus:outline-none focus:ring-2 focus:ring-accent/50"
              />
            </div>
          </div>
        </details>

        {/* Progress bar */}
        {uploading && (
          <div>
            <div className="flex items-center justify-between text-sm mb-2">
              <span className="text-text-secondary">
                {phase === 'uploading' ? '영상 업로드 중...' : '분석 시작 중...'}
              </span>
              <span className="text-text-primary font-mono">{progress}%</span>
            </div>
            <div className="h-2 bg-bg-secondary rounded-full overflow-hidden">
              <div
                className="h-full bg-gradient-to-r from-accent to-purple-400 rounded-full transition-all duration-300 ease-out"
                style={{ width: `${progress}%` }}
              />
            </div>
          </div>
        )}

        <div className="sticky bottom-[calc(4.5rem+env(safe-area-inset-bottom))] md:static z-10 -mx-2 px-2 py-2 bg-bg-elevated/95 backdrop-blur-sm md:mx-0 md:p-0 md:bg-transparent md:backdrop-blur-none rounded-xl">
          <button
            type="submit"
            disabled={!file || uploading || !effectiveProfileId}
            className="w-full min-h-12 bg-accent hover:bg-accent-hover text-white font-semibold rounded-xl px-4 py-3 text-sm transition-all duration-200 disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer shadow-lg md:shadow-none"
          >
            {uploading ? '업로드 중...' : '업로드 및 분석 시작'}
          </button>
        </div>
      </form>
    </div>
  );
}
