import type { Translate } from '../../i18n';
import type { FactoryYield } from '../../types';

interface OutcomeBarProps {
  yieldFigures: FactoryYield;
  t: Translate;
}

export function OutcomeBar({ yieldFigures, t }: OutcomeBarProps) {
  const total = yieldFigures.flows || 1;
  const parts = [
    ['delivered', yieldFigures.delivered],
    ['failed', yieldFigures.failed],
    ['inflight', yieldFigures.inProgress]
  ] as const;
  const label = t('fx.outcomes.aria', {
    d: yieldFigures.delivered,
    f: yieldFigures.failed,
    p: yieldFigures.inProgress,
    n: yieldFigures.flows
  });

  return (
    <div className="aisf-outcomes">
      <div className="aisf-outcome-bar" role="img" aria-label={label}>
        {parts.map(([kind, count]) => count > 0 && (
          <span
            key={kind}
            className={`aisf-outcome-segment aisf-outcome-${kind}`}
            style={{ flexGrow: count / total }}
            title={t(`fx.seg.${kind}`, { n: count })}
          />
        ))}
      </div>
      <p className="aisf-muted">{label}</p>
    </div>
  );
}
