import { Button } from '@patternfly/react-core';
import { useState, type JSX } from 'react';
import { dur } from '../../format';
import type { Translate } from '../../i18n';
import type { Lane } from '../../utils/timeline';

// One screenful of problem lanes before the "more" button steps in.
const STEP = 10;

// Port of the legacy blockReason: what blocks a lane, in words.
function problemReason(lane: Lane, t: Translate): string {
  const s = lane.final;
  if (!s) return t('blocked');
  if (s.outcome === 'quarantined') return t('quarantined.what', { noun: t(`noun.${s.stage}`) });
  return s.diagnostic ? s.diagnostic.replace(/-/g, ' ') : t('blocked');
}

// The time the problem started: its quarantine, block or terminal event.
function problemAt(lane: Lane): number {
  const s = lane.final;
  if (!s) return lane.lastActivityMs;
  return (s.quarantined || s.blocked || s.terminal || { t: s.drawEndMs }).t;
}

const PROBLEM_ICON: Record<Lane['classification'], string> = {
  blocked: '⏸',
  failed: '✕',
  inflight: '⏱',
  delivered: '⏱'
};

/** The rows of the problems list, capped at `shown`. Exported so tests can
 * exercise the cap and stepping without a DOM. */
export function ProblemsList(props: {
  lanes: Lane[];
  shown: number;
  nowMs: number;
  onOpenLane?: (key: string) => void;
  t: Translate;
}): JSX.Element {
  const { lanes, shown, nowMs, onOpenLane, t } = props;
  return (
    <ul className="tlc-problem-list">
      {lanes.slice(0, shown).map((lane) => {
        const s = lane.final;
        const text = (lane.issue ? `#${lane.issue} ` : '') + problemReason(lane, t) +
          (s && s.diagnostic && s.outcome === 'quarantined' ? ` · ${s.diagnostic}` : '');
        const note = t('problems.ago', { d: dur(nowMs - problemAt(lane)) });
        return (
          <li key={lane.key}>
            <button
              type="button"
              className="tlc-problem-btn"
              title={`${text} · ${note}`}
              onClick={() => onOpenLane?.(lane.key)}
              data-control="problem-open"
              data-option={lane.key}
            >
              <span className="tlc-problem-icon" aria-hidden="true">{PROBLEM_ICON[lane.classification]}</span>
              <span className="tlc-problem-text">{text}</span>
              <span className="tlc-problem-note">{note}</span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}

/** "What is wrong now": the count of problem lanes and their reasons, newest
 * first, capped at 10 rows with a "more" button stepping +10. */
export function ProblemsPanel(props: {
  lanes: Lane[];
  onOpenLane?: (key: string) => void;
  t: Translate;
}): JSX.Element {
  const { lanes, onOpenLane, t } = props;
  const [shown, setShown] = useState(STEP);
  const nowMs = Date.now();
  return (
    <section className="tlc-problems" aria-label={t('problems.title')}>
      <h2 className="tlc-section-head">
        <span>{t('problems.title')}</span>
        <span className="tlc-problems-count">{lanes.length}</span>
      </h2>
      <ProblemsList lanes={lanes} shown={shown} nowMs={nowMs} onOpenLane={onOpenLane} t={t} />
      {lanes.length > shown && (
        <Button variant="link" onClick={() => setShown((n) => n + STEP)} data-control="problems-more">
          {t('problems.more', { n: Math.min(shown + STEP, lanes.length) })}
        </Button>
      )}
    </section>
  );
}
