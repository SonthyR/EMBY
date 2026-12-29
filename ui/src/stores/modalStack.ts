// Shared stack for UiDialog and UiDrawer so nested overlays coordinate body
// scroll-locking and only the topmost overlay handles Escape.

const openStack: symbol[] = []

export function pushModal(id: symbol) {
  if (!openStack.includes(id)) openStack.push(id)
  if (openStack.length === 1 && typeof document !== 'undefined') {
    document.body.style.overflow = 'hidden'
  }
}

export function popModal(id: symbol) {
  const idx = openStack.indexOf(id)
  if (idx >= 0) openStack.splice(idx, 1)
  if (openStack.length === 0 && typeof document !== 'undefined') {
    document.body.style.overflow = ''
  }
}

export function isTopModal(id: symbol): boolean {
  return openStack.length > 0 && openStack[openStack.length - 1] === id
}
