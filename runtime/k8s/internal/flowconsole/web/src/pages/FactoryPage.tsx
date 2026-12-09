import {
  Alert,
  Bullseye,
  Card,
  CardBody,
  ExpandableSection,
  Gallery,
  Grid,
  GridItem,
  PageSection,
  Spinner,
  Title
} from '@patternfly/react-core';
import { useEffect, useState } from 'react';
import { fetchFactory } from '../api/client';
import { FailureList } from '../components/factory/FailureList';
import { FlowList } from '../components/factory/FlowList';
import { IncidentList } from '../components/factory/IncidentList';
import { LotsChart } from '../components/factory/LotsChart';
import { MetricCard } from '../components/factory/MetricCard';
import { OutcomeBar } from '../components/factory/OutcomeBar';
import { StationTable } from '../components/factory/StationTable';
import { dur, pct, stamp } from '../format';
import type { Translate } from '../i18n';
import type { FactoryDocument } from '../types';
import { doraTiles } from '../utils/factory';

function useFactory() {
  const [doc, setDoc] = useState<FactoryDocument | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    let stopped = false;
    let timer = 0;
    let inFlight: AbortController | null = null;
    const load = async () => {
      inFlight?.abort();
      const controller = new AbortController();
      inFlight = controller;
      try {
        const next = await fetchFactory(controller.signal);
        if (stopped) return;
        setDoc(next);
        setFailed(false);
      } catch (error) {
        if (!stopped && !(error instanceof DOMException && error.name === 'AbortError')) setFailed(true);
      } finally {
        if (!stopped) timer = window.setTimeout(load, 10000);
      }
    };
    load();
    return () => {
      stopped = true;
      window.clearTimeout(timer);
      inFlight?.abort();
    };
  }, []);

  return { doc, failed };
}

function windowText(doc: FactoryDocument, t: Translate): string {
  const w = doc.window;
  let text = w.from ? t('fx.window', { from: stamp(w.from), to: stamp(w.to || w.now), n: w.events }) : t('fx.window.empty');
  if (w.span) text += t('fx.window.span', { span: w.span });
  text += t('fx.window.read', { t: stamp(w.now) });
  if (w.truncated) text += t('fx.window.truncated');
  return text;
}

export function FactoryPage({ t }: { t: Translate }) {
  const { doc, failed } = useFactory();

  if (!doc) {
    return (
      <PageSection>
        {failed ? <Alert variant="danger" title={t('fx.error')} isInline /> : (
          <Bullseye className="aisf-loading"><Spinner aria-label={t('fx.loading')} /></Bullseye>
        )}
      </PageSection>
    );
  }

  const y = doc.yield;
  const metrics = [
    { label: t('fx.success'), value: pct(y.successRate), note: t('fx.success.note', { n: y.delivered, m: y.terminal }), help: t('fx.success.help') },
    { label: t('fx.fpy'), value: pct(y.firstPassYield), note: t('fx.fpy.note', { n: y.firstPass, m: y.terminal }), help: t('fx.fpy.help') },
    { label: t('fx.recovery'), value: pct(y.repairRecovery), note: t('fx.recovery.note', { n: y.repairedDelivered, m: y.repairedTerminal }), help: t('fx.recovery.help') },
    { label: t('fx.inprogress'), value: String(y.inProgress), note: t('fx.inprogress.note', { b: y.blocked, n: y.flows }), help: t('fx.inprogress.help') },
    { label: t('fx.lead'), value: dur(doc.lots.leadP50Ms), note: doc.lots.count ? t('fx.lead.note', { p90: dur(doc.lots.leadP90Ms), n: doc.lots.count }) : t('fx.lead.none'), help: t('fx.lead.help') },
    { label: t('fx.andon'), value: String(doc.incidents.open), note: t('fx.andon.note', { n: doc.incidents.total }), help: t('fx.andon.help') }
  ];

  return (
    <PageSection>
      <div className="aisf-page-head">
        <Title headingLevel="h1">{t('fx.title')}</Title>
        <p className="aisf-muted">{windowText(doc, t)}</p>
      </div>
      {failed && <Alert variant="warning" title={t('fx.error')} isInline className="aisf-alert" />}

      <Gallery hasGutter minWidths={{ default: '160px', md: '190px' }} className="aisf-metrics">
        {metrics.map((metric) => <MetricCard key={metric.label} {...metric} />)}
      </Gallery>

      <Title headingLevel="h2" className="aisf-section-title">{t('fx.dora.title')}</Title>
      <Gallery hasGutter minWidths={{ default: '180px', md: '220px' }} className="aisf-metrics">
        {doraTiles(doc.dora, t).map((metric) => <MetricCard key={metric.label} {...metric} />)}
      </Gallery>

      <OutcomeBar yieldFigures={doc.yield} t={t} />

      <Grid hasGutter className="aisf-factory-grid">
        <GridItem span={12}><StationTable stations={doc.stations} bottleneck={doc.bottleneck} t={t} /></GridItem>
        <GridItem xl2={6} xl={6}><FailureList failures={doc.failures} t={t} /></GridItem>
        <GridItem xl2={6} xl={6}><LotsChart lots={doc.lots} t={t} /></GridItem>
        <GridItem xl2={6}><IncidentList incidents={doc.incidents} t={t} /></GridItem>
        <GridItem xl2={6}><FlowList flows={doc.flows} totalFlows={doc.yield.flows} t={t} /></GridItem>
      </Grid>

      <Card className="aisf-definitions">
        <CardBody>
          <ExpandableSection toggleText={t('fx.defs')}>
            <ul>
              {['flow', 'outcome', 'rates', 'cause', 'stations', 'times', 'bottleneck', 'lots', 'dora', 'incidents', 'window'].map((key) => (
                <li key={key}>{t(`fx.def.${key}`)}</li>
              ))}
            </ul>
          </ExpandableSection>
        </CardBody>
      </Card>
    </PageSection>
  );
}
