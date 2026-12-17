// A skeleton of the overview's shape rather than a sentence: the page keeps
// its layout while the cell answers, so nothing jumps when it arrives.
export default function Loading() {
  return (
    <div className="animate-pulse space-y-4" aria-label="Loading">
      <div className="h-5 w-40 rounded bg-edge/60" />
      <div className="h-40 rounded-lg bg-panel" />
      <div className="grid grid-cols-2 gap-3 md:grid-cols-3">
        {Array.from({ length: 6 }, (_, i) => (
          <div key={i} className="h-20 rounded-lg bg-panel" />
        ))}
      </div>
    </div>
  );
}
