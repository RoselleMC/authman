import { Field } from "./Field";
import { Input } from "./Input";
import { Select } from "./Select";
import { useI18n } from "../i18n/I18nProvider";

export interface DeploymentLocationConfig {
  location_mode?: "auto" | "manual";
  location_country_code?: string;
  location_country?: string;
  location_region?: string;
  location_city?: string;
  location_latitude?: number | null;
  location_longitude?: number | null;
}

interface Props {
  value: DeploymentLocationConfig;
  onChange: (patch: Partial<DeploymentLocationConfig>) => void;
  autoHint?: string;
  testIdPrefix?: string;
}

function nullableNumber(value: string): number | null {
  if (!value.trim()) return null;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : null;
}

export function DeploymentLocationFields({ value, onChange, autoHint, testIdPrefix = "deployment-location" }: Props) {
  const { t } = useI18n();
  const mode = value.location_mode === "manual" ? "manual" : "auto";
  return (
    <div className="settings-form-grid">
      <Field label={t("deploymentLocation.mode")} hint={mode === "auto" ? autoHint : undefined}>
        <Select
          value={mode}
          onChange={(next) => onChange({ location_mode: next === "manual" ? "manual" : "auto" })}
          options={[
            { value: "auto", label: t("deploymentLocation.auto") },
            { value: "manual", label: t("deploymentLocation.manual") },
          ]}
          testId={`${testIdPrefix}-mode`}
        />
      </Field>
      {mode === "manual" ? (
        <>
          <Field label={t("deploymentLocation.countryCode")}>
            <Input value={value.location_country_code || ""} onChange={(event) => onChange({ location_country_code: event.target.value.toUpperCase() })} maxLength={2} mono data-testid={`${testIdPrefix}-country-code`} />
          </Field>
          <Field label={t("deploymentLocation.country")}>
            <Input value={value.location_country || ""} onChange={(event) => onChange({ location_country: event.target.value })} />
          </Field>
          <Field label={t("deploymentLocation.region")}>
            <Input value={value.location_region || ""} onChange={(event) => onChange({ location_region: event.target.value })} />
          </Field>
          <Field label={t("deploymentLocation.city")}>
            <Input value={value.location_city || ""} onChange={(event) => onChange({ location_city: event.target.value })} />
          </Field>
          <Field label={t("deploymentLocation.latitude")}>
            <Input type="number" min={-90} max={90} step="any" value={value.location_latitude ?? ""} onChange={(event) => onChange({ location_latitude: nullableNumber(event.target.value) })} data-testid={`${testIdPrefix}-latitude`} />
          </Field>
          <Field label={t("deploymentLocation.longitude")}>
            <Input type="number" min={-180} max={180} step="any" value={value.location_longitude ?? ""} onChange={(event) => onChange({ location_longitude: nullableNumber(event.target.value) })} data-testid={`${testIdPrefix}-longitude`} />
          </Field>
        </>
      ) : null}
    </div>
  );
}
