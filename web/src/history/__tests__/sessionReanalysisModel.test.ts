import { describe, expect, it } from '@jest/globals';
import {
  DEFAULT_SESSION_REANALYSIS_MODEL,
  SESSION_REANALYSIS_MODEL_OPTIONS,
  buildSessionReanalysisCallArgs,
  resolveSelectedReanalysisModel,
} from '../sessionReanalysisModel';

describe('SessionReanalysisPanel model selection', () => {
  it('defaults to gemini-4-carbon and exposes carbon and hydrogen options in order', () => {
    expect(DEFAULT_SESSION_REANALYSIS_MODEL).toBe('gemini-4-carbon');
    expect(SESSION_REANALYSIS_MODEL_OPTIONS).toHaveLength(2);
    expect(SESSION_REANALYSIS_MODEL_OPTIONS.map((opt) => opt.value)).toEqual([
      'gemini-4-carbon',
      'gemini-4-hydrogen',
    ]);
    for (const option of SESSION_REANALYSIS_MODEL_OPTIONS) {
      expect(option.label.trim().length).toBeGreaterThan(0);
      expect(option.description.trim().length).toBeGreaterThan(0);
    }
  });

  it('normalizes missing or unknown selections back to gemini-4-carbon', () => {
    expect(resolveSelectedReanalysisModel(undefined)).toBe('gemini-4-carbon');
    expect(resolveSelectedReanalysisModel('unknown-model')).toBe('gemini-4-carbon');
    expect(resolveSelectedReanalysisModel('gemini-4-hydrogen')).toBe('gemini-4-hydrogen');
    expect(resolveSelectedReanalysisModel('gemini-4-carbon')).toBe('gemini-4-carbon');
  });

  it('passes the selected model as the 4th positional argument to createSessionReanalysis', () => {
    expect(
      buildSessionReanalysisCallArgs({
        sessionId: 'WARMUP-20261201-01JTEST',
        clientRequestId: 'req-1',
        appearanceHints: '  black top  ',
        wodDescription: '  Mobility flow  ',
        wodStartSecs: null,
      }),
    ).toEqual([
      'WARMUP-20261201-01JTEST',
      'req-1',
      'black top',
      'gemini-4-carbon',
      'Mobility flow',
      null,
    ]);

    expect(
      buildSessionReanalysisCallArgs({
        sessionId: 'WOD-20261201-01JTEST',
        clientRequestId: 'req-2',
        model: 'gemini-4-hydrogen',
        appearanceHints: '   ',
        wodDescription: '   ',
        wodStartSecs: 135,
      }),
    ).toEqual([
      'WOD-20261201-01JTEST',
      'req-2',
      undefined,
      'gemini-4-hydrogen',
      undefined,
      135,
    ]);
  });
});
