export type SessionReanalysisModelId = 'gemini-4-carbon' | 'gemini-4-hydrogen' | 'gemini-helium';

export interface SessionReanalysisModelOption {
  value: SessionReanalysisModelId;
  label: string;
  description: string;
}

export const DEFAULT_SESSION_REANALYSIS_MODEL: SessionReanalysisModelId = 'gemini-4-carbon';

export const SESSION_REANALYSIS_MODEL_OPTIONS: readonly SessionReanalysisModelOption[] = [
  {
    value: 'gemini-4-carbon',
    label: '정밀 재분석 (Gemini 4 Carbon)',
    description: '기본값 · 워밍업/고난도 동작을 상위 모델로 정밀 재평가합니다.',
  },
  {
    value: 'gemini-4-hydrogen',
    label: '표준 재분석 (Gemini 4 Hydrogen)',
    description: '빠른 표준 모델로 전체 영상을 재평가합니다.',
  },
  {
    value: 'gemini-helium',
    label: '표준 재분석 (Gemini Helium)',
    description: 'Helium으로 운동 구간을 다시 분석해 기존 결과와 비교할 수 있습니다.',
  },
];

export function resolveSelectedReanalysisModel(selected?: string): SessionReanalysisModelId {
  return SESSION_REANALYSIS_MODEL_OPTIONS.find((option) => option.value === selected)?.value
    ?? DEFAULT_SESSION_REANALYSIS_MODEL;
}

export interface SessionReanalysisRequestArgs {
  sessionId: string;
  clientRequestId: string;
  appearanceHints?: string;
  model?: SessionReanalysisModelId;
  wodDescription?: string;
  wodStartSecs?: number | null;
}

export function buildSessionReanalysisCallArgs(
  input: SessionReanalysisRequestArgs,
): [string, string, string | undefined, string | undefined, string | undefined, number | null | undefined] {
  return [
    input.sessionId,
    input.clientRequestId,
    input.appearanceHints?.trim() || undefined,
    resolveSelectedReanalysisModel(input.model),
    input.wodDescription?.trim() || undefined,
    input.wodStartSecs,
  ];
}
