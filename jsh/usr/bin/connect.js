'use strict';

const process = require('process');
const env = process.env;
const parseArgs = require('util/parseArgs');

const options = {
    help: { type: 'boolean', short: 'h', description: 'Show this help message', default: false },
}

const positionals = [
    { name: 'connection', type: 'string', optional: true, description: '[[user:password@]host[:port]]' }
];

let showHelp = true;
let config = {};
let connection = null;
try {
    const parsed = parseArgs(process.argv.slice(2), {
        options,
        allowPositionals: true,
        allowNegative: false,
        positionals: positionals
    });
    config = parsed.values;
    connection = parsed.namedPositionals.connection;
    showHelp = config.help
}
catch (err) {
    console.println(err.message);
}

if (showHelp) {
    console.println(parseArgs.formatHelp({
        usage: 'Usage: connect [options] [user:password@]host[:port]',
        options,
        positionals: positionals
    }));
    process.exit(showHelp ? 0 : 1);
}

const user = env.get('NEOSHELL_USER');
const password = env.get('NEOSHELL_PASSWORD');
const identityFile = env.get('NEOSHELL_IDENTITY_FILE');
const serverIdentity = env.get('NEOSHELL_SERVER_IDENTITY');

env.set('NEOSHELL_USER', null);
env.set('NEOSHELL_PASSWORD', null);
env.set('NEOSHELL_IDENTITY_FILE', null);
env.set('NEOSHELL_SERVER_IDENTITY', null);

if (connection && connection.length > 0) {
    // connect [user:password@]host[:port]
    const atIdx = connection.indexOf('@');
    // connect user/password
    const slashIdx = connection.indexOf('/');
    if (atIdx > 0) {
        const authPart = connection.substring(0, atIdx);
        const hostPart = connection.substring(atIdx + 1);
        const colonIdx = authPart.indexOf(':');
        if (colonIdx > 0) {
            env.set('NEOSHELL_USER', authPart.substring(0, colonIdx));
            env.set('NEOSHELL_PASSWORD', authPart.substring(colonIdx + 1));
        } else {
            env.set('NEOSHELL_USER', authPart);
        }
        connection = hostPart; // update "NEOSHELL_HOST"
    } else if (slashIdx > 0) {
        env.set('NEOSHELL_USER', connection.substring(0, slashIdx));
        env.set('NEOSHELL_PASSWORD', connection.substring(slashIdx + 1));
        connection = ""; // keep current "NEOSHELL_HOST"
    }
    if (connection && connection.length > 0) {
        env.set('NEOSHELL_HOST', connection);
    }
}

try {
    process.exec('neo-shell')
} finally {
    env.set('NEOSHELL_USER', user);
    env.set('NEOSHELL_PASSWORD', password);
    env.set('NEOSHELL_IDENTITY_FILE', identityFile);
    env.set('NEOSHELL_SERVER_IDENTITY', serverIdentity);
}
console.println("disconnected from neo-shell");