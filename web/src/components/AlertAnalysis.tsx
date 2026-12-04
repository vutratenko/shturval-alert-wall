import { useEffect, useRef, useState } from 'react';
import type { Alert } from '../types';

type Evidence = { id: string; title: string; detail: string };
type Result = {
  id: string;
  status: string;
  evidence?: Evidence[];
  plan?: { cluster: string; namespace: string; name: string; expiresAt: string };
  planHash?: string;
  alertState?: string;
  fixAt?: string;
  report?: {
    summary: string;
    findings: { evidenceId: string; text: string }[] | null;
    limitations: string[] | null;
    nextChecks?: string[];
  };
};

export function AlertAnalysis({ source, alerts, onClose }: {
  source: string;
  alerts: Alert[];
  onClose: () => void;
}) {
  const [result, setResult] = useState<Result>();
  const [error, setError] = useState('');
  const [approving, setApproving] = useState(false);
  const [approvalError, setApprovalError] = useState('');
  const panel = useRef<HTMLElement>(null);
  useEffect(() => {
    panel.current?.focus({ preventScroll: true });
    panel.current?.scrollIntoView?.({ block: 'start' });
    setResult(undefined);
    setError('');
    const controller = new AbortController();
    const { signal } = controller;
    let timer: ReturnType<typeof setTimeout>;
    function fail() {
      if (!signal.aborted) setError('Не удалось получить анализ.');
    }
    async function poll(id: string) {
      try {
        const response = await fetch('/api/analyses/' + encodeURIComponent(id), { signal, cache: 'no-store' });
        if (!response.ok) return fail();
        const next: Result = await response.json();
        if (signal.aborted) return;
        setResult(next);
        if (next.status === 'analyzing') timer = setTimeout(() => void poll(id), 1500);
      } catch {
        fail();
      }
    }
    async function start() {
      try {
        const response = await fetch('/api/analyses', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ alerts: alerts.map(({ fingerprint, startsAt }) => ({ source, fingerprint, startsAt })) }),
          signal,
        });
        if (!response.ok) return fail();
        const { id } = await response.json() as { id: string };
        if (!signal.aborted) void poll(id);
      } catch {
        fail();
      }
    }
    void start();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [alerts, source]);

  useEffect(() => {
    setApproving(false);
    setApprovalError('');
  }, [alerts]);

  useEffect(() => {
    if (!result?.fixAt || !['applying', 'verifying', 'unconfirmed'].includes(result.status) ||
      Date.now() - Date.parse(result.fixAt) > 10 * 60_000) return;
    const controller = new AbortController();
    const timer = setTimeout(async () => {
      try {
        const response = await fetch('/api/analyses/' + encodeURIComponent(result.id),
          { cache: 'no-store', signal: controller.signal });
        if (response.ok) setResult(await response.json() as Result);
      } catch {
        if (!controller.signal.aborted) setApprovalError('Не удалось проверить результат операции.');
      }
    }, 2500);
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [result]);

  async function approve() {
    if (!result?.planHash || approving) return;
    setApproving(true);
    setApprovalError('');
    try {
      const response = await fetch('/api/analyses/' + encodeURIComponent(result.id) + '/approve', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ planHash: result.planHash }),
      });
      if (!response.ok) {
        setApprovalError(response.status === 409 ? 'План устарел. Запустите разбор заново.' : 'Не удалось подтвердить план.');
      }
      const updated = await fetch('/api/analyses/' + encodeURIComponent(result.id), { cache: 'no-store' });
      if (updated.ok) {
        const next: Result = await updated.json();
        setResult((current) => current?.id === result.id ? next : current);
      }
    } catch {
      setApprovalError('Не удалось проверить результат подтверждения.');
    } finally {
      setApproving(false);
    }
  }

  const statusText: Record<string, string> = {
    applying: 'Заявка исполняется',
    verifying: 'Проверяем состояние Deployment',
    succeeded: 'Rollout завершён',
    rollout_failed: 'Rollout не завершился в срок',
    unconfirmed: 'Результат операции пока неизвестен',
    stale: 'План или Deployment изменился',
    denied: 'В доступе отказано',
  };
  const alertText: Record<string, string> = { firing: 'Алерт ещё горит', resolved: 'Алерт исчез', unknown: 'Состояние алерта неизвестно' };
  return (
    <section ref={panel} tabIndex={-1} className="alert-card alert-analysis" aria-label="Разбор алертов">
      <header className="analysis-heading">
        <h3>{alerts.length === 1 ? alerts[0].alertname : `Разбор алертов (${alerts.length})`}</h3>
        <button type="button" className="btn-quiet" onClick={onClose}>Закрыть разбор</button>
      </header>
      {error ? <p role="alert">{error}</p> : !result || result.status === 'analyzing' ? (
        <p role="status">Собираем контекст и анализируем…</p>
      ) : result.report ? (
        <>
          <p>{result.report.summary}</p>
          {result.report.findings?.length ? (
            <ul>{result.report.findings.map((finding, i) => {
              const index = result.evidence?.findIndex((item) => item.id === finding.evidenceId) ?? -1;
              return <li key={i}>{finding.text}{index >= 0 && <small> [{index + 1}]</small>}</li>;
            })}</ul>
          ) : null}
          {result.report.nextChecks?.length ? (
            <div>
              <h4>Что проверить</h4>
              <ol>{result.report.nextChecks.map((item, i) => <li key={i}>{item}</li>)}</ol>
            </div>
          ) : null}
          {result.report.limitations?.length ? (
            <details>
              <summary>Ограничения</summary>
              <ul>{result.report.limitations.map((item, i) => <li key={i}>{item}</li>)}</ul>
            </details>
          ) : null}
          {result.evidence?.length ? (
            <details>
              <summary>Источники ({result.evidence.length})</summary>
              <ol>{result.evidence.map((item) => <li key={item.id}>{item.title} · {item.detail}</li>)}</ol>
            </details>
          ) : null}
          {result.plan && (
            <div className="silence-confirm">
              <p>Перезапустить Deployment {result.plan.namespace}/{result.plan.name} · {result.plan.cluster}</p>
              <p>Проверка результата — обновлённые реплики доступны, состояние алерта проверяется отдельно.</p>
              {result.planHash && result.status === 'ready' && (
                <button className="btn-quiet" type="button" disabled={approving} onClick={() => void approve()}>
                  {approving ? 'Подтверждаем…' : 'Исправить'}
                </button>
              )}
              {result.status === 'ready' && !result.planHash && (
                <p>План больше недоступен. Запустите разбор заново.</p>
              )}
              {statusText[result.status] && <p role="status">{statusText[result.status]}</p>}
              {result.alertState && <p>{alertText[result.alertState]}</p>}
              {approvalError && <p role="alert">{approvalError}</p>}
            </div>
          )}
        </>
      ) : <p role="status">Анализ завершился без отчёта. Запустите его ещё раз.</p>}
    </section>
  );
}
