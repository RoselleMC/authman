import { useNavigate } from "react-router-dom";
import { Tabs, useI18n } from "@authman/shared";

export type OverviewTab = "summary" | "map";

export function OverviewTabs({ value }: { value: OverviewTab }) {
  const { t } = useI18n();
  const navigate = useNavigate();

  return (
    <Tabs<OverviewTab>
      value={value}
      onChange={(next) => navigate(next === "summary" ? "/" : "/overview/map")}
      tabs={[
        { value: "summary", label: t("admin.overview.tab.summary"), icon: "gauge" },
        { value: "map", label: t("admin.overview.tab.map"), icon: "map" },
      ]}
    />
  );
}
