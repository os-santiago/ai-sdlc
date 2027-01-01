import type { JSX } from 'react';
import { dur } from '../../format';
import type { Translate } from '../../i18n';
import type { WorkDocument, WorkSplit } from '../../types';

const WORK_GLYPH: Record<string, string> = { generative: '✦', automated: '⚙' };
const WORK_CLASSES = ['generative', 'automated'] as const;

// Share of working time that was generative, in whole percent
// (legacy work.js share).
function shareOf(w: WorkSplit): number {
  const total = w.generativeMs + w.automatedMs;
  return total > 0 ? Math.round((w.generativeMs / total) * 100) : 0;
}

// "12 model calls, 3 min · 31 automated steps, 9 min incl. 2 Tekton builds"
// (legacy work.js sentence).
export function workSentence(w: WorkSplit, t: Translate): string {
  const gen = t(w.modelCalls === 1 ? 'work.calls.one' : 'work.calls', { n: w.modelCalls, d: dur(w.generativeMs) });
  const auto = t(w.automatedSteps === 1 ? 'work.steps.one' : 'work.steps', { n: w.automatedSteps, d: dur(w.automatedMs) }) +
    (w.toolRuns ? t(w.toolRuns === 1 ? 'work.tools.one' : 'work.tools', { n: w.toolRuns }) : '');
  return `${gen} · ${auto}`;
}

const isEmpty = (w: WorkSplit) =>
  w.generativeMs <= 0 && w.automatedMs <= 0 && w.modelCalls <= 0 && w.automatedSteps <= 0;

/** The overall work strip: how small the agent's share of the flow is — a
 * two-part bar of generative and automated time with a text alternative, the
 * share in percent and the sentence summary (legacy renderWork/splitBar). */
export function WorkStrip(props: {
  work: WorkDocument;
  t: Translate;
}): JSX.Element {
  const { work, t } = props;
  const w = work.overall;
  const total = w.generativeMs + w.automatedMs;
  const share = shareOf(w);
  const empty = isEmpty(w);
  const sentence = workSentence(w, t);
  return (
    <section className="tlc-work" aria-label={t('work.title')}>
        <h2 className="tlc-work-title">
          {t('work.title')}{' '}
          <span className="tlc-work-share">{empty ? '–' : t('work.share', { p: share })}</span>
        </h2>
        <div
          className="tlc-work-bar"
          role="img"
          aria-label={t('work.aria', { g: share, a: total > 0 ? 100 - share : 0, sentence })}
        >
          {WORK_CLASSES.map((workClass) => {
            const ms = workClass === 'generative' ? w.generativeMs : w.automatedMs;
            if (ms <= 0) return null;
            return (
              <span
                key={workClass}
                className={`tlc-work-seg tlc-work-${workClass}`}
                style={{ flexGrow: ms }}
                title={`${t(`work.${workClass}`)} · ${dur(ms)}`}
              />
            );
          })}
        </div>
        {empty ? (
          <p className="tlc-work-sentence">{t('work.none')}</p>
        ) : (
          <div className="tlc-work-stats">
            {w.modelCalls > 0 && (
              <span className="tlc-work-stat">
                <span className="tlc-work-glyph-generative" aria-hidden="true">✦</span>
                <strong>{t(w.modelCalls === 1 ? 'work.stat.calls.one' : 'work.stat.calls', { n: w.modelCalls })}</strong>
                <span className="tlc-work-stat-time">{dur(w.generativeMs)}</span>
              </span>
            )}
            {w.automatedSteps > 0 && (
              <span className="tlc-work-stat">
                <span className="tlc-work-glyph-automated" aria-hidden="true">⚙</span>
                <strong>{t(w.automatedSteps === 1 ? 'work.stat.steps.one' : 'work.stat.steps', { n: w.automatedSteps })}</strong>
                <span className="tlc-work-stat-time">{dur(w.automatedMs)}</span>
              </span>
            )}
            {w.toolRuns > 0 && (
              <span className="tlc-work-stat">
                <strong>{t(w.toolRuns === 1 ? 'work.stat.tools.one' : 'work.stat.tools', { n: w.toolRuns })}</strong>
              </span>
            )}
          </div>
        )}
        <p className="tlc-work-key">
          {WORK_CLASSES.map((workClass) => (
            <span key={workClass}>
              <span className={`tlc-work-glyph-${workClass}`} aria-hidden="true">{WORK_GLYPH[workClass]}</span>
              {' '}{t(`work.key.${workClass}`)}{' '}
            </span>
          ))}
        </p>
    </section>
  );
}
