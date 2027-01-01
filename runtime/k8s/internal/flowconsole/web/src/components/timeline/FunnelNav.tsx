import type { JSX } from 'react';
import type { Translate } from '../../i18n';
import { stageColors, STAGE_INITIAL, type FunnelBand } from '../../utils/timeline';

// verb.* names the running form of a stage ("generating"); stages without a
// verb entry fall back to their noun label, like the legacy stageVerb.
const stageVerb = (t: Translate, stage: string): string => {
  const verb = t(`verb.${stage}`);
  return verb === `verb.${stage}` ? t(`stage.${stage}`) : verb;
};

const bandName = (t: Translate, band: FunnelBand): string => {
  const raw = band.stage ? stageVerb(t, band.stage) : t(`funnel.${band.key}`);
  return raw.charAt(0).toUpperCase() + raw.slice(1);
};

const bandNote = (t: Translate, band: FunnelBand): string | null =>
  band.swatch ? t(`funnel.${band.key}.note`) : null;

/** The "where the work is now" strip of the legacy header: one clickable band
 * per funnel stage, showing the count of lanes whose current station it is. */
export function FunnelNav(props: {
  bands: FunnelBand[];
  onBandClick?: (band: FunnelBand) => void;
  /** The band key filtering the chart right now, if any (for aria-pressed). */
  activeKey?: string;
  theme?: 'light' | 'dark';
  t: Translate;
}): JSX.Element {
  const { bands, onBandClick, activeKey, theme = 'dark', t } = props;
  const colors = stageColors(theme);
  return (
    <nav className="tlc-funnel" aria-label={t('funnel.aria')}>
      <span className="tlc-funnel-title">{t('funnel.title')}</span>
      {bands.map((band) => {
        const name = bandName(t, band);
        const note = bandNote(t, band);
        return (
          <button
            type="button"
            key={band.key}
            className={`tlc-funnel-band${band.count === 0 ? ' tlc-zero' : ''}${activeKey === band.key ? ' tlc-active' : ''}`}
            aria-pressed={activeKey === band.key}
            aria-label={t(band.count === 1 ? 'funnel.label.one' : 'funnel.label', { name, n: band.count })}
            title={note ?? undefined}
            onClick={() => onBandClick?.(band)}
            data-control="funnel-band"
            data-option={band.key}
          >
            <span
              className={`tlc-swatch${band.swatch ? ` tlc-swatch-${band.swatch}` : ''}`}
              style={band.stage ? { background: colors[band.stage] } : undefined}
              aria-hidden="true"
            >
              {band.stage ? STAGE_INITIAL[band.stage] : ''}
            </span>
            <span className="tlc-funnel-count">{band.count}</span>
            <span className="tlc-funnel-name" title={note ?? undefined}>{name}</span>
          </button>
        );
      })}
    </nav>
  );
}
