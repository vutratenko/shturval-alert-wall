import { useCallback, useEffect, useState } from 'react';
import { urlBase64ToUint8Array, type PushToggleState } from './pushDevice';

export function usePushToggle() {
  const [state, setState] = useState<PushToggleState>('loading');

  useEffect(() => {
    let cancel = false;
    void (async () => {
      if (!('serviceWorker' in navigator) || !('PushManager' in window) || !('Notification' in window)) {
        if (!cancel) setState('unsupported');
        return;
      }
      try {
        const reg = await navigator.serviceWorker.ready;
        if (cancel) return;
        if (Notification.permission === 'denied') {
          setState('denied');
          return;
        }
        const existing = await reg.pushManager.getSubscription();
        if (cancel) return;
        if (existing) {
          const response = await putSubscription(existing);
          if (!cancel) setState(response.ok ? 'on' : 'off');
          return;
        }
        setState('off');
      } catch {
        if (!cancel) setState('unsupported');
      }
    })();
    return () => {
      cancel = true;
    };
  }, []);

  const toggle = useCallback(async () => {
    if (state === 'denied' || state === 'unsupported' || state === 'loading') return;
    const reg = await navigator.serviceWorker.ready;
    if (state === 'on') {
      const existing = await reg.pushManager.getSubscription();
      if (existing) {
        const endpoint = existing.endpoint;
        await existing.unsubscribe();
        await deleteSubscription(endpoint);
      }
      setState('off');
      return;
    }
    const perm = await Notification.requestPermission();
    if (perm === 'denied') {
      setState('denied');
      return;
    }
    if (perm !== 'granted') return;
    const res = await fetch('/api/push/vapid', { credentials: 'same-origin' });
    if (!res.ok) return;
    const body = (await res.json()) as { publicKey?: string };
    if (!body.publicKey) return;
    const options = {
      userVisibleOnly: true,
      applicationServerKey: urlBase64ToUint8Array(body.publicKey),
    };
    const sub = await reg.pushManager.subscribe(options);
    const registered = await putSubscription(sub);
    if (registered.status === 404 && await sub.unsubscribe()) {
      // An existing browser endpoint can belong to a previous wall account.
      const replacement = await reg.pushManager.subscribe(options);
      setState((await putSubscription(replacement)).ok ? 'on' : 'off');
    } else {
      setState(registered.ok ? 'on' : 'off');
    }
  }, [state]);

  return { state, toggle };
}

async function putSubscription(sub: PushSubscription) {
  return fetch('/api/push/subscription', {
    method: 'PUT',
    credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(sub),
  });
}

async function deleteSubscription(endpoint: string) {
  await fetch('/api/push/subscription', {
    method: 'DELETE',
    credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ endpoint }),
  });
}
