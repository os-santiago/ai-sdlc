import { Alert, Button, Card, CardBody, Label, PageSection, Title } from '@patternfly/react-core';
import { useEffect, useRef } from 'react';
import { useFactoryFlow } from '../api/useFactoryFlow';
import { dur, stamp } from '../format';
import type { Translate } from '../i18n';
import type { FactoryFlow } from '../types';
import {
  causeLabel,
  flowOutcome,
  flowPublished,
  issueURL,
  milestoneGaps,
  milestoneLabel,
  moduleLine,
  productionURL,
  progressBadge,
  progressSummary,
  pullsURL,
  stateLabel,
  stateOf,
  STATES,
  stationLabel
} from '../utils/factory';

interface FlowDrillDownPageProps {
  lane: string;
  t: Translate;
}

interface ForgeLink {
  href: string;
  label: string;
}

// The milestone stepper of the drill-down: every milestone with its state,
// time, the time since the previous timed milestone, and its diagnostic
// (ui/progress.js stepper). aria-current marks the flow's current milestone.
export function FlowStepper({ flow, t }: { flow: FactoryFlow; t: Translate }) {
  const between = milestoneGaps(flow.milestones);
  return (
    <ol className="aisf-stepper">
      {(flow.milestones || []).map((milestone, index) => {
        const state = stateOf(milestone);
        const attempt = milestone.attempt ?? 0;
        const gap = between[index];
        let when = '';
        if (milestone.at) when = stamp(milestone.at);
        else if (state === 'reached') when = t('pg.inferred');
        return (
          <li
            key={`${milestone.module || ''}:${milestone.name}:${index}`}
            className={`aisf-step aisf-step-${state}`}
            aria-current={milestone.name === flow.progress?.current ? 'step' : undefined}
          >
            <span className="aisf-step-dot" aria-hidden="true" />
            <span className="aisf-step-name">{milestoneLabel(milestone.name, t)}</span>
            <span className="aisf-step-state">
              {t(`pg.state.${state}`)}{milestone.sub === 'external-review' ? ` · ${t('pg.sub.external-review')}` : ''}
            </span>
            <span className="aisf-step-time">{when}</span>
            <span className="aisf-step-gap">{gap !== null ? t('pg.gap', { d: dur(gap) }) : ''}</span>
            {milestone.diagnostic && ['failed', 'stopped', 'blocked'].includes(state) && (
              <span className="aisf-step-diag">{causeLabel(milestone.diagnostic, t)}</span>
            )}
            {attempt > 1 && <span className="aisf-step-attempt">{t('fx.attempt', { n: attempt })}</span>}
            {milestone.trace ? <span className="aisf-step-trace">{milestone.trace}</span> : null}
          </li>
        );
      })}
    </ol>
  );
}

// Per-flow drill-down of a factory lane (#/flow/<owner>/<repo>/<issue>): the
// React port of the legacy #flowview (ui/app.js renderFlow).
export function FlowDrillDownPage({ lane, t }: FlowDrillDownPageProps) {
  const { doc, failed } = useFactoryFlow(lane);
  const headRef = useRef<HTMLDivElement>(null);
  // Moving into the drill-down lands focus on the title, as the legacy view did.
  useEffect(() => {
    (headRef.current?.querySelector('h1') as HTMLElement | null)?.focus({ preventScroll: true });
  }, [lane]);

  const [repository, number] = lane.split('#');
  const issue = Number(number);
  const flow = doc?.flow;

  let summary = '';
  if (!flow) summary = doc === null ? t('flow.missing') : doc === undefined ? t('flow.loading') : '';
  else summary = progressSummary(flow, t);
  const activity = flow
    ? flow.outcome === 'in-progress'
      ? `${t('flow.now')}: ${t('flow.activity', { station: stationLabel(flow.station, t), state: stateLabel(flow.state, t) })}`
      : t('flow.ended', { t: stamp(flow.decided.time) })
    : '';

  // The issue link is shown even before the flow's read lands; the PR search
  // only once published, the production link only when a valid one is set.
  const links: ForgeLink[] = [];
  const issueLink = issueURL(repository, issue);
  if (issueLink) links.push({ href: issueLink, label: t('flow.issue', { n: issue }) });
  if (flow && flowPublished(flow)) {
    const pulls = pullsURL(repository, issue);
    if (pulls) links.push({ href: pulls, label: t('flow.pulls') });
  }
  const production = doc ? productionURL(doc.productionUrl) : null;
  if (production) links.push({ href: production, label: t('flow.production') });

  const outcome = flow ? flowOutcome(flow, t) : null;
  const badge = flow ? progressBadge(flow, t) : '';

  return (
    <PageSection>
      <div className="aisf-flow-head" ref={headRef}>
        <Button component="a" variant="link" isInline href="#flows" title={t('flow.back.flows.title')}>
          {t('flow.back.flows')}
        </Button>
        <Title headingLevel="h1" tabIndex={-1}>{t('flow.title', { name: `#${issue}` })}</Title>
        <span className="aisf-muted">{repository}</span>
        {outcome && <Label color={outcome.color} isCompact>{outcome.text}</Label>}
        {badge && <Label color="purple" variant="outline" isCompact>{badge}</Label>}
      </div>
      <Card>
        <CardBody>
          {failed && <Alert variant="warning" title={t('flow.error')} isInline className="aisf-alert" />}
          <p className="aisf-flow-summary" role="status" aria-live="polite">{summary}</p>
          {activity && <p className="aisf-flow-activity aisf-muted">{activity}</p>}
          {links.length > 0 && (
            <p className="aisf-flow-links">
              {links.map((link) => <a key={link.href} href={link.href} target="_blank" rel="noopener noreferrer">{link.label}</a>)}
            </p>
          )}
          {flow && <FlowStepper flow={flow} t={t} />}
          {flow?.modules?.length ? (
            <div className="aisf-flow-modules">
              <Title headingLevel="h2">{t('flow.modules', { r: flow.progress?.revision || '' })}</Title>
              <ul>
                {flow.modules.map((module, index) => (
                  <li key={index} className={`aisf-module-${STATES.includes(module.state) ? module.state : 'pending'}`}>
                    {moduleLine(module, t)}
                  </li>
                ))}
              </ul>
            </div>
          ) : null}
          {doc && !doc.outerLoop && <p className="aisf-flow-note aisf-muted">{t('flow.outer.off')}</p>}
          <p className="aisf-flow-note aisf-muted">{t('flow.def')}</p>
          {doc && <p className="aisf-flow-note aisf-muted">{t('flow.read', { t: stamp(doc.window.now) })}</p>}
        </CardBody>
      </Card>
    </PageSection>
  );
}
