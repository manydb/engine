// Class names and helpers shared by the dialogs.
// a dialog's button row: it sticks to the bottom of the scrolling body (whose bottom padding is 18px), so Save and
// Cancel stay in reach in a form longer than the window
export const ACTIONS = 'sticky bottom-[-18px] z-[1] -mb-[18px] mt-[6px] pt-3 pb-[18px] bg-panel flex justify-end items-center gap-2'
export const ROW = 'flex items-center gap-2.5 my-2 text-[12.5px]'
export const TH = 'text-left p-1 border-b border-rule-2 font-medium text-ink-2'
export const TD = 'p-1 border-b border-rule align-top'
export const msg = (e: unknown) => (e instanceof Error ? e.message : String(e))
