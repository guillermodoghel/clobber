// The admin's own fallback. Without it the route inherits /dashboard/loading.tsx,
// which says "Loading environments..." because it was written for the
// environment list, and that is the line the operator stared at for 300 seconds
// (CLO-271). It should now be a blink: the page's shell awaits nothing, so this
// only covers the layout's staff check.
export default function Loading() {
  return <div className="text-sm text-dim">Loading admin...</div>;
}
