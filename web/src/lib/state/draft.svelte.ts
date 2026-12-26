// Compares by what they say: an entry typed away and back is the same entry.
const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

/**
 * What a field shows: the saved value, or what is entered but not saved yet. The page reads what is
 * saved again by itself (refresh.ts), also while someone is choosing or typing, so an entry stays
 * until it is saved, refused or taken back, whatever was saved elsewhere meanwhile.
 */
export class Draft<T> {
  #saved: () => T;
  #of: () => unknown;
  #entered = $state.raw<{ value: T; of: unknown } | null>(null);
  #saving = 0;
  // Counts the saves, to tell the latest one.
  #saves = 0;
  // The entry that was refused and stays in its field to be put right.
  #refused: unknown = null;

  /** `of` names the thing the field belongs to (a rule's id): an entry never shows on another one. */
  constructor(saved: () => T, of: () => unknown = () => null) {
    this.#saved = saved;
    this.#of = of;
  }

  get value() {
    return this.#entered && this.#entered.of === this.#of() ? this.#entered.value : this.#saved();
  }
  set value(value: T) {
    // While a save is on its way the saved value is about to change, so going back to it is an entry too.
    this.#entered = !this.#saving && same(value, this.#saved()) ? null : { value, of: this.#of() };
  }

  /** Shows the saved value again. */
  drop() {
    this.#entered = null;
  }

  /** On leaving the field: drops an entry the browser saw as no change, so it was never sent. */
  leave() {
    if (!this.#saving && !same(this.#entered, this.#refused)) this.drop();
  }

  /**
   * Sends the entry, then shows the saved value again, unless something newer was entered meanwhile.
   * `send` resolves false when it was refused: the field then snaps back, or keeps the entry with 'keep'.
   */
  async save(send: () => unknown, refused: 'snap' | 'keep' = 'snap') {
    const sent = this.#entered;
    let ok: unknown = false;
    this.#refused = null;
    this.#saving++;
    const nth = ++this.#saves;
    try {
      ok = await send();
    } finally {
      this.#saving--;
      // Typed away and back it is what was sent, but once another save followed it is a newer entry.
      if (this.#entered === sent || (nth === this.#saves && same(this.#entered, sent))) {
        if (ok === false && refused === 'keep') this.#refused = sent;
        else this.drop();
      } else if (!this.#saving && this.#entered && same(this.#entered.value, this.#saved())) this.drop();
    }
  }
}
