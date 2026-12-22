import { Link } from 'react-router-dom';

export function UploadPage() {
  return (
    <div className="max-w-xl mx-auto">
      <div className="rounded-2xl border border-border bg-bg-elevated p-6 sm:p-8 text-center space-y-4">
        <h1 className="text-2xl font-bold text-text-primary">웹 직접 업로드 중지 안내</h1>
        <p className="text-sm text-text-secondary leading-relaxed">
          현재 운동 영상은 Polar H10 심박 센서 데이터와 함께 수집하기 때문에 웹 직접 업로드를 지원하지 않습니다.
          모바일 앱에서 운동을 촬영하면 자동으로 분석되어 기록 목록에 표시됩니다.
        </p>
        <div className="pt-2">
          <Link
            to="/"
            className="inline-flex min-h-11 items-center justify-center rounded-xl bg-accent hover:bg-accent-hover px-5 py-2.5 text-sm font-semibold text-white transition-colors"
          >
            기록으로 돌아가기
          </Link>
        </div>
      </div>
    </div>
  );
}
