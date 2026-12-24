import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it } from 'vitest';
import { configureLanguage } from '../../../l10n';
import { TurnReview } from '../LiveActivityBars';

afterEach(async () => {
  cleanup();
  await configureLanguage('en');
});

// The daemon words the status, the names and the reason for the request; the
// states and the verdict's kind are fixed words, so the viewer names them.
it('names review states and the verdict in the reader\'s language', async () => {
  await configureLanguage('fr');
  const { container } = render(<TurnReview openReviewer={() => {}} review={{
    status: 'la relecture a échoué',
    roles: [
      { label: 'Relecteur 1', state: 'running', child_session_id: 'child-1' },
      { label: 'Relecteur 2', state: 'findings' },
      { label: 'Relecteur 3', state: 'constructor' },
    ],
    verdict: { kind: 'failed', text: 'raison' },
  }} />);
  expect(screen.getByRole('button', { name: 'Relecteur 1 : en cours' })).toBeInTheDocument();
  expect(screen.getByText('Relecteur 2 : constats')).toBeInTheDocument();
  expect(screen.getByText('Relecteur 3 : constructor')).toBeInTheDocument();
  const verdict = screen.getByTitle('raison');
  expect(verdict).toHaveTextContent('échec : raison');
  expect(verdict).toHaveClass('text-danger');
  expect(container).not.toHaveTextContent(/running|findings|failed/);
});
