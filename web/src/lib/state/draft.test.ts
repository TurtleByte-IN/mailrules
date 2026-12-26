import { expect, it } from 'vitest';
import { Draft } from './draft.svelte';

/** A save that is on its way until `answer` is called. */
function slow() {
  let answer!: (ok: boolean) => void;
  const sent = new Promise<boolean>((r) => (answer = r));
  return { send: () => sent, answer };
}

it('keeps what was entered while an older entry was being saved, also when that is the old value again', async () => {
  let saved = 'a';
  const d = new Draft(() => saved);
  for (const newer of ['c', 'a']) {
    saved = 'a';
    d.value = 'b';
    const { send, answer } = slow();
    const done = d.save(send);
    d.value = newer;
    d.leave();
    saved = 'b';
    answer(true);
    await done;
    expect(d.value).toBe(newer);
    d.drop();
  }
});

it('a refused entry snaps back, or stays with "keep", also when the field is left', async () => {
  const d = new Draft(() => 'a');
  d.value = 'b';
  await d.save(async () => false);
  expect(d.value).toBe('a');
  d.value = 'b';
  await d.save(async () => false, 'keep');
  d.leave();
  expect(d.value).toBe('b');
});

it('leaving the field drops an entry that was never sent', () => {
  let saved = 'a';
  const d = new Draft(() => saved);
  d.value = 'ab';
  saved = 'z';
  d.value = 'a'; // what the field held on entering it: the browser sends no change
  d.leave();
  expect(d.value).toBe('z');
});

it('never shows an entry on another thing than it was made for', () => {
  let id = 1;
  const d = new Draft(() => 'saved ' + id, () => id);
  d.value = 'typed';
  id = 2;
  expect(d.value).toBe('saved 2');
});

it('typed back to what is being saved, it is that entry again: a refusal snaps it back or keeps it', async () => {
  for (const [refused, shows] of [['snap', 'a'], ['keep', 'b']] as const) {
    const d = new Draft(() => 'a');
    d.value = 'b';
    const { send, answer } = slow();
    const done = d.save(send, refused);
    d.value = 'bx';
    d.value = 'b';
    answer(false);
    await done;
    d.leave();
    expect(d.value).toBe(shows);
  }
});

it('a refused entry typed back stays when the field is left, until it is sent again', async () => {
  const d = new Draft(() => 'a');
  d.value = 'b';
  await d.save(async () => false, 'keep');
  d.value = 'bx';
  d.value = 'b';
  d.leave();
  expect(d.value).toBe('b');
  await d.save(async () => true);
  expect(d.value).toBe('a');
  d.value = 'b'; // no longer the refused one
  d.leave();
  expect(d.value).toBe('a');
});

it.each([[true, true], [true, false], [false, true], [false, false]])(
  'with two saves on their way, going back to the first entry is the newest one: it stays and can be sent (first saved: %s, second saved: %s)',
  async (first, second) => {
    for (const refused of ['snap', 'keep'] as const) {
      let saved = 'a';
      const d = new Draft(() => saved);
      const [one, two, three] = [slow(), slow(), slow()];
      d.value = 'b';
      const s1 = d.save(one.send, refused);
      d.value = 'c';
      const s2 = d.save(two.send, refused);
      d.value = 'b';
      if (first) saved = 'b';
      one.answer(first);
      await s1;
      expect(d.value).toBe('b');
      const s3 = d.save(three.send, refused);
      if (second) saved = 'c';
      two.answer(second);
      await s2;
      expect(d.value).toBe('b');
      saved = 'b';
      three.answer(true);
      await s3;
      saved = 'z';
      expect(d.value).toBe('z');
    }
  },
);
