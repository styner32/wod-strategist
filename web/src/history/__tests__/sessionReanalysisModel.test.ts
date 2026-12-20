import { describe, expect, it } from '@jest/globals';
import {
  DEFAULT_SESSION_REANALYSIS_MODEL,
  SESSION_REANALYSIS_MODEL_OPTIONS,
  buildSessionReanalysisCallArgs,
  resolveSelectedReanalysisModel,
} from '../sessionReanalysisModel';

describe('SessionReanalysisPanel model selection', () => {
  it('defaults to gemini-4-carbon and lists Carbon, Hydrogen and Helium in order', () => {
    expect(DEFAULT_SESSION_REANALYSIS_MODEL).toBe('gemini-4-carbon');
    expect(SESSION_REANALYSIS_MODEL_OPTIONS.map((opt) => opt.value)).toEqual([
      'gemini-4-carbon',
      'gemini-4-hydrogen',
      'gemini-helium',
    ]);
    for (const option of SESSION_REANALYSIS_MODEL_OPTIONS) {
      expect(option.label.trim().length).toBeGreaterThan(0);
      expect(option.description.trim().length).toBeGreaterThan(0);
    }
  });

  it('normalizes missing or unknown selections back to gemini-4-carbon', () => {
    expect(resolveSelectedReanalysisModel(undefined)).toBe('gemini-4-carbon');
    expect(resolveSelectedReanalysisModel('unknown-model')).toBe('gemini-4-carbon');
    expect(resolveSelectedReanalysisModel('gemini-4-helium')).toBe('gemini-4-carbon');
  });

  it.each(SESSION_REANALYSIS_MODEL_OPTIONS)('passes $value through selection and the API arguments', ({ value }) => {
    const model = resolveSelectedReanalysisModel(value);
    expect(model).toBe(value);
    const args = buildSessionReanalysisCallArgs({
      sessionId: 'WOD-20261201-01JTEST',
      clientRequestId: 'req-model',
      model,
    });
    expect(args[3]).toBe(value);
  });

  it('preserves the default model and trims optional API arguments', () => {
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
