import type { TarpBinding } from './tarp'

// ClosePrompt asks what deleting a live pane's shape should mean.
//
// It exists because the two obvious readings are both reasonable and one of
// them is irreversible: "get this off my board" and "close this pane" look
// identical as a keystroke. tmux cannot un-kill a pane, and the shell being
// closed may hold an editor with unsaved work, so the destructive reading is
// never assumed — it is offered, alongside the harmless one.
export function ClosePrompt({
  panes,
  onKill,
  onRemove,
  onCancel,
}: {
  panes: readonly TarpBinding[]
  onKill: () => void
  onRemove: () => void
  onCancel: () => void
}) {
  if (panes.length === 0) return null
  const subject = panes.length === 1 ? 'this pane' : `these ${panes.length} panes`
  return (
    <div className="tarp-prompt-backdrop" role="dialog" aria-modal="true" aria-label="Close pane">
      <div className="tarp-prompt">
        <p className="tarp-prompt__title">Close {subject} in tmux?</p>
        <ul className="tarp-prompt__panes">
          {panes.map((pane) => (
            <li key={pane.uuid}>
              <code>{pane.paneId}</code> {pane.width}x{pane.height}
            </li>
          ))}
        </ul>
        <p className="tarp-prompt__note">
          Closing runs <code>kill-pane</code>. Anything still running there is killed and cannot be
          brought back — the recording is kept either way.
        </p>
        <div className="tarp-prompt__actions">
          <button type="button" onClick={onCancel}>
            Keep on board
          </button>
          <button type="button" onClick={onRemove}>
            Remove from board only
          </button>
          <button type="button" className="tarp-prompt__danger" onClick={onKill}>
            Close in tmux
          </button>
        </div>
      </div>
    </div>
  )
}
