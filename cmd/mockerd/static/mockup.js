// Buttons marked data-demo stand in for downloads and other file operations
// that the mockup does not perform.
document.addEventListener('click', (e) => {
  if (e.target.matches('button[data-demo]')) {
    alert('Mockup only — no files or accounts were changed.');
  }
});
