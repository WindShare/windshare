// Older runtimes would treat every command as an imported module and exit successfully.
if (import.meta.main === undefined) {
  throw new Error('Desktop builds require import.meta.main support. Use Node.js 24.2 or later.');
}
