// Synthetic Qt Widgets client for the private labwc MCP smoke.
#include <QApplication>
#include <QJsonArray>
#include <QJsonDocument>
#include <QKeyEvent>
#include <QLineEdit>
#include <QMouseEvent>
#include <QPainter>
#include <QVBoxLayout>
#include <QWidget>
#include <cstdio>

class Fixture final : public QWidget {
public:
    explicit Fixture(bool editable) : QWidget(nullptr, Qt::Window | Qt::FramelessWindowHint) {
        setWindowTitle(QStringLiteral("OCU Labwc Smoke"));
        setFixedSize(320, 200);
        if (editable) {
            auto *layout = new QVBoxLayout(this);
            auto *entry = new QLineEdit(this);
            entry->setAccessibleName(QStringLiteral("Synthetic editor"));
            layout->addWidget(entry);
            connect(entry, &QLineEdit::textChanged, this, [](const QString &text) {
                // A one-element array provides Qt JSON escaping for the string.
                const auto json = QJsonDocument(QJsonArray{text}).toJson(QJsonDocument::Compact);
                std::printf("text-changed %.*s\n", int(json.size() - 2), json.constData() + 1);
            });
            entry->setFocus();
        }
    }

protected:
    bool event(QEvent *event) override {
        if (event->type() == QEvent::WindowActivate) {
            std::puts("keyboard-focus");
        }
        return QWidget::event(event);
    }

    void paintEvent(QPaintEvent *) override {
        QPainter painter(this);
        painter.fillRect(rect(), QColor(48, 96, 144));
        painter.fillRect(QRect(180, 90, 140, 110), QColor(160, 64, 32));
    }

    void mousePressEvent(QMouseEvent *event) override {
        recordButton(event, "press");
    }

    void mouseDoubleClickEvent(QMouseEvent *event) override {
        recordButton(event, "press");
    }

    void mouseReleaseEvent(QMouseEvent *event) override {
        recordButton(event, "release");
    }

    void mouseMoveEvent(QMouseEvent *event) override {
        if (event->buttons().testFlag(Qt::LeftButton)) {
            std::printf("held-motion %d %d\n", int(event->position().x()), int(event->position().y()));
        }
    }

    void keyPressEvent(QKeyEvent *event) override {
        recordKey(event, "press");
    }

    void keyReleaseEvent(QKeyEvent *event) override {
        recordKey(event, "release");
    }

private:
    static void recordButton(const QMouseEvent *event, const char *kind) {
        std::printf("button-%s-event %d %d %d\n", kind, int(event->button()),
                    int(event->position().x()), int(event->position().y()));
    }

    static void recordKey(const QKeyEvent *event, const char *kind) {
        // Share the GTK fixture's log convention: Shift=1, Control=4.
        const auto mods = event->modifiers();
        const int mask = (mods.testFlag(Qt::ShiftModifier) ? 1 : 0) |
                         (mods.testFlag(Qt::ControlModifier) ? 4 : 0);
        std::printf("key-%s-event %u %d\n", kind, event->nativeVirtualKey(), mask);
    }
};

int main(int argc, char **argv) {
    std::setvbuf(stdout, nullptr, _IOLBF, 0);
    QCoreApplication::setAttribute(Qt::AA_CompressHighFrequencyEvents, false);
    QApplication app(argc, argv);
    Fixture window(app.arguments().contains(QStringLiteral("--text-fixture")));
    window.show();
    return app.exec();
}
