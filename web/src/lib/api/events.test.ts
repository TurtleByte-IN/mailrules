import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { close, onReconnect, open, subscribe, type Events } from './events';

// Shaped like MessageAction in api/openapi.yaml.
const undoneAction: Events['action.undone'] = {
  id: 21, message_id: 1, account_id: 1, decision_id: 11, batch_id: 5, kind: 'move', folder: 'Jobs', from_folder: 'INBOX', to_folder: 'Jobs',
  status: 'undone', error: '', created_at: 1000, undone_at: 2000,
};

class FakeEventSource {
  static made: FakeEventSource[] = [];
  listeners = new Map<string, (e: MessageEvent) => void>();
  closed = false;
  readyState = 0;
  constructor(public url: string) {
    FakeEventSource.made.push(this);
  }
  addEventListener(name: string, fn: (e: MessageEvent) => void) {
    this.listeners.set(name, fn);
  }
  close() {
    this.closed = true;
  }
  emit(name: string, data: unknown) {
    this.listeners.get(name)?.({ data: JSON.stringify(data) } as MessageEvent);
  }
}

beforeEach(() => {
  FakeEventSource.made = [];
  vi.stubGlobal('EventSource', FakeEventSource);
});
afterEach(() => {
  close();
  vi.unstubAllGlobals();
});

describe('events', () => {
  it('opens no connection until open() is called, and then only one', () => {
    subscribe('action.undone', () => {});
    expect(FakeEventSource.made).toHaveLength(0);
    open();
    open();
    expect(FakeEventSource.made.map((s) => s.url)).toEqual(['/api/events']);
  });

  it('hands parsed data to the subscribers of that event only', () => {
    const undone = vi.fn();
    const changed = vi.fn();
    subscribe('action.undone', undone);
    subscribe('rules.changed', changed);
    open();
    FakeEventSource.made[0].emit('action.undone', undoneAction);
    expect(undone).toHaveBeenCalledExactlyOnceWith(undoneAction);
    expect(changed).not.toHaveBeenCalled();
  });

  it('stops calling a handler after it unsubscribes', () => {
    const handler = vi.fn();
    const stop = subscribe('action.undone', handler);
    open();
    stop();
    FakeEventSource.made[0].emit('action.undone', undoneAction);
    expect(handler).not.toHaveBeenCalled();
  });

  describe('after a break', () => {
    let stop = () => {};
    const again = vi.fn();
    beforeEach(() => {
      vi.useFakeTimers();
      again.mockClear();
      stop = onReconnect(again);
      open();
    });
    afterEach(() => {
      stop();
      vi.useRealTimers();
    });
    const made = FakeEventSource;
    const answered = (i: number) => made.made[i].emit('open', null);
    const lost = (i: number, readyState: number) => {
      made.made[i].readyState = readyState;
      made.made[i].emit('error', null);
    };

    it('says so once the stream is open again, not when it first opens', () => {
      answered(0);
      expect(again).not.toHaveBeenCalled();
      lost(0, 0); // the browser connects again by itself
      lost(0, 0);
      expect(again).not.toHaveBeenCalled();
      answered(0);
      expect(again).toHaveBeenCalledOnce();
      vi.advanceTimersByTime(120_000);
      expect(made.made).toHaveLength(1);
      stop();
      lost(0, 0);
      answered(0);
      expect(again).toHaveBeenCalledOnce();
    });

    it('opens a new stream when an error answer ended it for good, less and less often until one opens', () => {
      lost(0, 2);
      vi.advanceTimersByTime(2999);
      expect(made.made).toHaveLength(1);
      vi.advanceTimersByTime(1);
      expect(made.made).toHaveLength(2);
      lost(1, 2);
      vi.advanceTimersByTime(5999);
      expect(made.made).toHaveLength(2);
      vi.advanceTimersByTime(1);
      expect(made.made).toHaveLength(3);
      for (let i = 2; i < 10; i++) {
        lost(i, 2);
        vi.advanceTimersByTime(60_000);
        expect(made.made).toHaveLength(i + 2);
      }
      expect(again).not.toHaveBeenCalled();
      answered(10); // something may have happened since the page was loaded, though none was ever open
      expect(again).toHaveBeenCalledOnce();
      lost(10, 2);
      vi.advanceTimersByTime(3000);
      expect(made.made).toHaveLength(12);
    });

    it('opens none once the person signed out', () => {
      lost(0, 2);
      close();
      vi.advanceTimersByTime(120_000);
      expect(made.made).toHaveLength(1);
      open(); // signed in again: everything is loaded then
      answered(1);
      expect(again).not.toHaveBeenCalled();
    });
  });

  describe('while the page is out of sight', () => {
    let hidden = false;
    let stop = () => {};
    const again = vi.fn();
    const show = (on: boolean) => {
      hidden = !on;
      document.dispatchEvent(new Event('visibilitychange'));
    };
    const streams = () => FakeEventSource.made.map((s) => (s.closed ? 'closed' : 'open'));
    beforeEach(() => {
      hidden = false;
      vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden);
      again.mockClear();
      stop = onReconnect(again);
    });
    afterEach(() => {
      stop();
      vi.restoreAllMocks();
    });

    it('holds no stream, and reads again what it missed when it is shown', () => {
      open();
      FakeEventSource.made[0].emit('open', null);
      show(false);
      expect(streams()).toEqual(['closed']);
      show(true);
      expect(streams()).toEqual(['closed', 'open']);
      expect(again).not.toHaveBeenCalled();
      FakeEventSource.made[1].emit('open', null);
      expect(again).toHaveBeenCalledOnce();
    });

    it('opened out of sight, it waits for the page to be shown', () => {
      hidden = true;
      open();
      expect(streams()).toEqual([]);
      show(true);
      FakeEventSource.made[0].emit('open', null);
      expect(streams()).toEqual(['open']);
      expect(again).toHaveBeenCalledOnce();
    });

    it('lets go of it when the page is left, and opens one when Back shows it again', () => {
      open();
      dispatchEvent(new Event('pagehide'));
      expect(streams()).toEqual(['closed']);
      dispatchEvent(new Event('pageshow'));
      show(true);
      expect(streams()).toEqual(['closed', 'open']);
    });

    it('opens none when it is shown after the person signed out', () => {
      open();
      show(false);
      close();
      show(true);
      expect(streams()).toEqual(['closed']);
    });
  });

  it('close() ends the stream and lets open() start a new one', () => {
    open();
    close();
    expect(FakeEventSource.made[0].closed).toBe(true);
    open();
    expect(FakeEventSource.made).toHaveLength(2);
  });
});
