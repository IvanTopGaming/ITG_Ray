import { useId, useLayoutEffect, useRef, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Lock, X } from "lucide-react";
import type { RuleView } from "@/lib/rulesStore";
import { CONDITION_TYPES } from "./RuleEditor/types";
import { ConditionSummary } from "./RuleEditor/ConditionSummary";

type Props = { rule: RuleView; children: ReactNode; onClose: () => void };

export function SubscriptionRuleDialog({ rule, children, onClose }: Props) {
  const { t } = useTranslation();
  const titleId = useId();
  const ref = useRef<HTMLDialogElement>(null);
  const sections = CONDITION_TYPES.filter(({ key }) => rule.conditions[key]?.length);

  useLayoutEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    return () => dialog.close();
  }, []);

  return (
    <dialog
      ref={ref}
      closedby="any"
      aria-labelledby={titleId}
      onClose={(event) => { if (!event.currentTarget.open) onClose(); }}
      className="glass-elevated m-auto w-[560px] max-w-[90vw] overflow-hidden rounded-2xl p-0 text-white backdrop:bg-bg-0/65 backdrop:backdrop-blur-sm"
    >
      <div className="flex max-h-[82vh] flex-col select-text [overflow-wrap:anywhere]">
        <header className="flex items-start gap-3 border-b border-white/10 px-6 py-5">
          <div className="min-w-0 flex-1">
            <h2 id={titleId} className="max-h-[14vh] overflow-y-auto text-[17px] font-semibold tracking-tight">{rule.name}</h2>
            <div className="mt-2 flex max-h-[16vh] flex-wrap items-center gap-2 overflow-y-auto">{children}</div>
          </div>
          <button type="button" aria-label={t("common.close")} onClick={() => ref.current?.close()}
            className="-mr-1 rounded-lg p-1.5 text-white/65 transition-colors hover:bg-white/10 hover:text-white">
            <X className="h-4 w-4" />
          </button>
        </header>
        <div tabIndex={0} className="min-h-0 space-y-4 overflow-y-auto overscroll-contain px-6 py-5 focus-visible:outline-sky-300/60 focus-visible:-outline-offset-2">
          {sections.length === 0 && <p className="text-[13px] text-white/70">{t("ruleEditor.noConditions")}</p>}
          {sections.map(({ key }) => (
            <section key={key} className="whitespace-pre-wrap">
              <h3 className="mb-2 flex items-center gap-2 text-[13px] font-medium text-white/90">
                {t(`ruleEditor.conditions.${key === "domains" ? "domainsCard" : key}`)}
                <span className="text-[11px] text-white/55">{rule.conditions[key]?.length}</span>
              </h3>
              <ConditionSummary conditions={rule.conditions} chipsFor={key} />
            </section>
          ))}
        </div>
        <footer className="flex items-center gap-2 border-t border-white/10 px-6 py-3 text-[11.5px] text-white/60">
          <Lock className="h-3 w-3" /> {t("routing.readOnly")}
        </footer>
      </div>
    </dialog>
  );
}
