import { api } from './client';
import type { components } from './schema';

type S = components['schemas'];
export type Schedule = S['CleanupSchedule'];
export type ScheduleConfig = S['CleanupScheduleConfig'];
export type ScheduleRun = S['CleanupScheduleRun'];
export type ScheduleCheck = S['CleanupScheduleCheck'];
export type ScheduleRow = S['CleanupScheduleRow'];
export type BatchEmail = S['BatchEmail'];

const PATH = '/cleanup/schedules';

/** The person's own schedules with their latest runs, oldest first. */
export const list = () => api<{ items: Schedule[] }>('GET', PATH).then((r) => r.items);
/** Looks up, in the background, which emails a schedule would take now; it moves nothing. `id` is the one being changed. */
export const startCheck = (config: ScheduleConfig, id?: number) => api<{ check: ScheduleCheck }>('POST', PATH + '/check', { ...config, schedule_id: id }).then((r) => r.check);
/** The person's current check, or null. */
export const getCheck = () => api<{ check: ScheduleCheck | null }>('GET', PATH + '/check').then((r) => r.check);
export const discardCheck = () => api<void>('DELETE', PATH + '/check');
/** Switches the schedule on as its check says; `exclude` are the unticked rows, which it never takes. */
export const switchOn = (check_id: string, exclude: number[], allow_once: boolean) => api<{ schedule: Schedule }>('POST', PATH, { check_id, exclude, allow_once }).then((r) => r.schedule);
export const pause = (id: number) => api<{ schedule: Schedule }>('POST', `${PATH}/${id}/pause`).then((r) => r.schedule);
export const remove = (id: number) => api<void>('DELETE', `${PATH}/${id}`);
/** The emails a cleanup batch acted on. */
export const batchEmails = (batch: number) => api<{ items: BatchEmail[] }>('GET', `/batches/${batch}/emails`).then((r) => r.items);
