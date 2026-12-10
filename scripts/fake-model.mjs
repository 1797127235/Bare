// Fake OpenAI-compatible server for e2e: step 1 calls bash with the command
// given as argv[2] (default: create a marker file), step 2 finishes.
// Supports both plain JSON and SSE streaming (stream:true) so the agent's
// Stream path is exercised. Request bodies append to $BODIES_LOG when set.
import http from 'node:http';
import fs from 'node:fs';
const cmd = process.argv[2] || 'echo bare-run-e2e > marker.txt';
let n = 0;
const srv = http.createServer((req, res) => {
  let body = '';
  req.on('data', (c) => (body += c));
  req.on('end', () => {
    n++;
    if (process.env.BODIES_LOG) fs.appendFileSync(process.env.BODIES_LOG, body + '\n');
    const wantStream = (() => { try { return JSON.parse(body).stream === true; } catch { return false; } })();
    const usage1 = { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 };
    const usage2 = { prompt_tokens: 20, completion_tokens: 3, total_tokens: 23 };
    if (wantStream) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' });
      const send = (o) => res.write('data: ' + JSON.stringify(o) + '\n\n');
      const chunk = (delta, finish, usage) => send({
        id: 'c' + n, object: 'chat.completion.chunk',
        choices: [{ index: 0, delta, finish_reason: finish }], usage,
      });
      if (n === 1) {
        chunk({ role: 'assistant', tool_calls: [{ index: 0, id: 'call_1', type: 'function', function: { name: 'bash', arguments: '' } }] }, null);
        chunk({ tool_calls: [{ index: 0, function: { arguments: JSON.stringify({ command: cmd }) } }] }, null);
        chunk({}, 'tool_calls', usage1);
      } else {
        chunk({ role: 'assistant', content: 'e2e ' }, null);
        chunk({ content: 'done' }, null);
        chunk({}, 'stop', usage2);
      }
      res.write('data: [DONE]\n\n');
      res.end();
      return;
    }
    res.setHeader('content-type', 'application/json');
    if (n === 1) {
      res.end(JSON.stringify({
        id: 'c1', object: 'chat.completion',
        choices: [{ index: 0, finish_reason: 'tool_calls', message: {
          role: 'assistant', content: null,
          tool_calls: [{ id: 'call_1', type: 'function', function: {
            name: 'bash', arguments: JSON.stringify({ command: cmd }),
          } }],
        } }],
        usage: usage1,
      }));
    } else {
      res.end(JSON.stringify({
        id: 'c2', object: 'chat.completion',
        choices: [{ index: 0, finish_reason: 'stop', message: { role: 'assistant', content: 'e2e done' } }],
        usage: usage2,
      }));
    }
  });
});
srv.listen(0, '127.0.0.1', () => console.log(srv.address().port));