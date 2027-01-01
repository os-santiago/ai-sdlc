import { describe, expect, it } from 'vitest';
import { hasDoraData } from '../utils/factory';
import type { FactoryDORA } from '../types';

function dora(overrides: Partial<FactoryDORA>): FactoryDORA {
  return {
    windowDays: 7,
    deployments: 0,
    deploymentFrequency: null,
    productionChanges: 0,
    changeFailures: 0,
    pendingChanges: 0,
    changeFailureRate: null,
    restored: 0,
    openFailures: 0,
    mttrP50Seconds: null,
    mttrP90Seconds: null,
    leadChanges: 0,
    leadUnmeasured: 0,
    leadTimeForChangesP50Seconds: null,
    leadTimeForChangesP90Seconds: null,
    ...overrides
  };
}

describe('hasDoraData', () => {
  it('keeps the DORA card when the window only contains drills', () => {
    expect(hasDoraData(dora({ drills: 1, drillsRolledBack: 1 }))).toBe(true);
  });

  it('hides the DORA card when every operational count is empty', () => {
    expect(hasDoraData(dora({}))).toBe(false);
  });
});
