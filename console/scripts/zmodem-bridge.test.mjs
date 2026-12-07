import assert from 'node:assert/strict';
import test from 'node:test';
import { Receiver, Sender } from 'zmodem2';
import { createZmodemBridge } from '../src/components/serverops/zmodem-bridge.js';

const prompt = Buffer.from('\r\nfixture$ ');

test('sz 发送 ZFIN 应答并保留与拆包 OO 紧邻的终端提示符', async (t) => {
  const sender = new Sender(true);
  const file = Buffer.from('zmodem download fixture');
  const output = [];
  const errors = [];
  let received;
  t.mock.method(URL, 'createObjectURL', (blob) => {
    received = blob;
    return 'blob:fixture';
  });
  t.mock.timers.enable({ apis: ['setTimeout'] });
  globalThis.document = {
    createElement: () => ({ click() {}, remove() {} }),
    body: { appendChild() {} },
  };
  const bridge = createZmodemBridge({
    sendToRemote: (bytes) => { sender.feedIncoming(bytes); },
    writeToTerm: (bytes) => output.push(bytes),
    onError: (err) => errors.push(err),
  });

  try {
    await bridge.onTerminalOutput(sender.drainOutgoing());
    sender.startFile('fixture.txt', file.length);
    sender.finishSession();
    let oo;
    for (let i = 0; i < 20; i++) {
      const outgoing = sender.drainOutgoing();
      if (Buffer.from(outgoing).toString() === 'OO') {
        oo = outgoing;
        break;
      }
      await bridge.onTerminalOutput(outgoing);
      const chunk = sender.pollFile();
      if (chunk) sender.feedFile(file.subarray(chunk.offset, chunk.offset + chunk.len));
    }
    assert.ok(oo, '远端收到 ZFIN 后才会发 OO');
    assert.deepEqual(Buffer.from(await received.arrayBuffer()), file);
    await bridge.onTerminalOutput(oo.subarray(0, 1));
    assert.equal(bridge.isBusy(), true);
    await bridge.onTerminalOutput(Buffer.concat([oo.subarray(1), prompt]));
    assert.equal(bridge.isBusy(), false);
    assert.deepEqual(Buffer.concat(output), prompt);
    assert.deepEqual(errors, []);
  } finally {
    bridge.cancel();
    delete globalThis.document;
  }
});

test('rz 接收文件后向远端发送 OO 并结束传输状态', async () => {
  const data = Buffer.from('zmodem upload fixture');
  const receiver = new Receiver();
  const receive = [];
  const output = [];
  const wire = [];
  const errors = [];
  const fakeInput = {
    style: {},
    files: [new File([data], 'fixture.txt')],
    click() { queueMicrotask(() => this.onchange()); },
    addEventListener() {},
    remove() {},
  };
  globalThis.document = { createElement: () => fakeInput, body: { appendChild() {} } };
  globalThis.window = { addEventListener() {}, removeEventListener() {} };
  const bridge = createZmodemBridge({
    sendToRemote: (bytes) => wire.push(bytes),
    writeToTerm: (bytes) => output.push(bytes),
    onError: (err) => errors.push(err),
  });

  try {
    await bridge.onTerminalOutput(receiver.drainOutgoing());
    let finished = '';
    for (let i = 0; i < 200 && !finished; i++) {
      if (!wire.length) {
        await new Promise((resolve) => setTimeout(resolve, 5));
        continue;
      }
      const packet = wire.shift();
      if (Buffer.from(packet).toString() === 'OO') {
        finished = 'OO';
        await bridge.onTerminalOutput(prompt);
        continue;
      }
      receiver.feedIncoming(packet);
      const chunk = receiver.drainFile();
      if (chunk.length) receive.push(chunk);
      let outgoing = receiver.drainOutgoing();
      while (outgoing.length) {
        await bridge.onTerminalOutput(outgoing);
        outgoing = receiver.drainOutgoing();
      }
    }
    assert.equal(finished, 'OO');
    assert.deepEqual(Buffer.concat(receive), data);
    assert.equal(bridge.isBusy(), false);
    assert.deepEqual(Buffer.concat(output), prompt);
    assert.deepEqual(errors, []);
  } finally {
    bridge.cancel();
    delete globalThis.document;
    delete globalThis.window;
  }
});
