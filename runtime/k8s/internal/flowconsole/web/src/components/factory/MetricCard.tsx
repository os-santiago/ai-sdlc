import { Card, CardBody, CardTitle } from '@patternfly/react-core';

interface MetricCardProps {
  label: string;
  value: string;
  note: string;
  help: string;
}

export function MetricCard({ label, value, note, help }: MetricCardProps) {
  return (
    <Card isCompact isFullHeight className="aisf-metric" title={help}>
      <CardTitle>{label}</CardTitle>
      <CardBody>
        <div className="aisf-metric-value">{value}</div>
        <div className="aisf-metric-note" title={note}>{note}</div>
      </CardBody>
    </Card>
  );
}
