// The variable `today` of the prompt and the assertions: the date in New York, as YYYY-MM-DD.
module.exports = () => ({
  output: new Date().toLocaleDateString('sv-SE', { timeZone: 'America/New_York' }),
});
